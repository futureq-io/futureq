package storage

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/futureq-io/futureq/pkg/utils"
)

var ErrEventUpdating = errors.New("event is being updated")

// EventVersion identifies one observed, committed value of an event key.
type EventVersion struct {
	references *atomic.Int32
}

// Retain and Release protect an in-flight event from ordinary eviction.
// A handle can outlive deletion, eviction, or snapshot replacement.
func (v *EventVersion) Retain()  { v.references.Add(1) }
func (v *EventVersion) Release() { v.references.Add(-1) }

type cachedEvent struct {
	key           [utils.EventKeySize]byte
	version       *EventVersion
	value         EventValue
	receiptLoaded bool
	recent        atomic.Bool
}

// EventValue holds immutable event bytes and their current receipt override.
// A nil Receipt selects the receipt embedded in Data at publish time.
type EventValue struct {
	Data    []byte
	Receipt []byte
}

func (e *cachedEvent) touch() {
	if !e.recent.Load() {
		e.recent.Store(true)
	}
}

type eventMutation struct {
	writers  int
	overlap  bool
	previous *cachedEvent
}

// EventCache retains encoded event values across discovery and apply.
// All bytes returned by it are immutable.
type EventCache struct {
	shards          []eventCacheShard
	revision        atomic.Uint64
	restoreRevision atomic.Uint64
	restoring       atomic.Bool
}

type eventCacheShard struct {
	mu         sync.RWMutex
	entries    map[[utils.EventKeySize]byte]*list.Element
	pending    map[[utils.EventKeySize]byte]eventMutation
	writes     []eventWrite
	lru        list.List
	maxEntries int
}

type eventWrite struct {
	revision     uint64
	publishedKey [utils.EventKeySize]byte
	published    bool
}

func (w eventWrite) publishedEvent(key [utils.EventKeySize]byte) bool {
	return w.published && w.publishedKey == key
}

func (c *EventCache) shard(id [utils.EventKeySize]byte) *eventCacheShard {
	// Sequential event IDs distribute adjacent publish and dispatch work.
	eventID := binary.BigEndian.Uint64(id[utils.EventKeySize-8:])
	return &c.shards[eventID%uint64(len(c.shards))]
}

// Every key has a stable slot independent of cache residency. Collisions
// can reject an otherwise fresh observation, but never admit a stale one.
func (s *eventCacheShard) writeSlot(id [utils.EventKeySize]byte) uint64 {
	return xxhash.Sum64(id[:]) % uint64(len(s.writes))
}

// ConfigureEventCache uses the broker's preload message limit. Call it before
// sharing the database with workers. A nonpositive limit disables the cache.
func ConfigureEventCache(db DB, preloadMaxMessages int) {
	var cache *EventCache
	if preloadMaxMessages > 0 {
		n := min(runtime.GOMAXPROCS(0), preloadMaxMessages)
		cache = &EventCache{shards: make([]eventCacheShard, n)}
		for i := range cache.shards {
			shard := &cache.shards[i]
			shard.maxEntries = preloadMaxMessages / n
			if i < preloadMaxMessages%n {
				shard.maxEntries++
			}
			shard.writes = make([]eventWrite, 2*shard.maxEntries)
		}
	}
	switch engine := db.(type) {
	case *Pebble:
		engine.events = cache
	case *boltDB:
		engine.events = cache
	}
}

func EventCacheFor(db DB) *EventCache {
	if db, ok := db.(interface{ EventCache() *EventCache }); ok {
		return db.EventCache()
	}
	return nil
}

// Revision is captured before opening a scan snapshot. Observe compares it
// with writes to the observed key and with the snapshot recovery fence.
func (c *EventCache) Revision() uint64 {
	return c.revision.Load()
}

func (c *EventCache) Observe(key, value []byte, revision uint64) *EventVersion {
	if len(key) != utils.EventKeySize {
		return nil
	}
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	slot := shard.writeSlot(id)
	shard.mu.RLock()
	if c.restoring.Load() || revision < c.restoreRevision.Load() || revision < shard.writes[slot].revision {
		shard.mu.RUnlock()
		return nil
	}
	if event := shard.cached(id); event != nil {
		event.touch()
		shard.mu.RUnlock()
		return event.version
	}
	shard.mu.RUnlock()

	owned := bytes.Clone(value)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	lastWrite := shard.writes[slot]
	if c.restoring.Load() || revision < c.restoreRevision.Load() || revision < lastWrite.revision || shard.pending[id].writers != 0 {
		return nil
	}
	event := shard.entry(id).Value.(*cachedEvent)
	if event.value.Data == nil {
		event.value.Data = owned
		event.receiptLoaded = lastWrite.publishedEvent(id)
	}
	return event.version
}

// Lookup is used by serialized apply. A miss leaves the authoritative read
// to the caller. The returned bytes remain usable even if the entry is evicted.
func (c *EventCache) Lookup(key []byte) (EventValue, bool) {
	if len(key) != utils.EventKeySize {
		return EventValue{}, false
	}
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if !c.restoring.Load() {
		if event := shard.cached(id); event != nil {
			event.touch()
			return event.value, event.receiptLoaded
		}
	}
	return EventValue{}, false
}

// Load reserves a per-key version around a cold storage read. A mutation
// during that read invalidates the reservation, even if the commit fails.
func (c *EventCache) Load(db DB, key []byte) (EventValue, *EventVersion, bool, error) {
	if len(key) != utils.EventKeySize {
		return EventValue{}, nil, false, ErrNotFound
	}
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	if !c.restoring.Load() {
		if event := shard.cached(id); event != nil && event.receiptLoaded {
			event.touch()
			value := event.value
			shard.mu.RUnlock()
			return value, event.version, true, nil
		}
	}
	shard.mu.RUnlock()

	shard.mu.Lock()
	if c.restoring.Load() || shard.pending[id].writers != 0 {
		shard.mu.Unlock()
		return EventValue{}, nil, false, ErrEventUpdating
	}
	elem := shard.entry(id)
	event := elem.Value.(*cachedEvent)
	current := event.value
	published := shard.writes[shard.writeSlot(id)].publishedEvent(id)
	if event.receiptLoaded {
		event.touch()
		shard.mu.Unlock()
		return current, event.version, true, nil
	}
	shard.mu.Unlock()

	if current.Data == nil {
		data, closer, err := db.Get(key)
		if err != nil {
			return EventValue{}, nil, false, err
		}
		current.Data = bytes.Clone(data)
		_ = closer.Close()
	}
	if !published {
		var err error
		current.Receipt, err = ReadEventReceipt(db, key)
		if err != nil {
			return EventValue{}, nil, false, err
		}
	}

	shard.mu.Lock()
	defer shard.mu.Unlock()
	if c.restoring.Load() || shard.entries[id] != elem {
		return EventValue{}, nil, false, ErrEventUpdating
	}
	if !event.receiptLoaded {
		if event.value.Data == nil {
			event.value.Data = current.Data
		}
		event.value.Receipt = current.Receipt
		event.receiptLoaded = true
	}
	return event.value, event.version, false, nil
}

// WithCurrent keeps the version current through enqueue. Commit marks the key
// pending under the same shard lock before calling the storage engine.
func (c *EventCache) WithCurrent(key []byte, version *EventVersion, use func()) bool {
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if c.restoring.Load() {
		return false
	}
	event := shard.cached(id)
	if event == nil || event.version != version {
		return false
	}
	use()
	return true
}

// SetRestoring drops cached events and prevents fills during snapshot recovery.
func (c *EventCache) SetRestoring(restoring bool) {
	if restoring {
		c.restoring.Store(true)
		for i := range c.shards {
			shard := &c.shards[i]
			shard.mu.Lock()
			clear(shard.entries)
			clear(shard.writes)
			shard.lru.Init()
			shard.mu.Unlock()
		}
	}
	c.restoreRevision.Store(c.revision.Add(1))
	if !restoring {
		c.restoring.Store(false)
	}
}

// The shard lock must be held. Pending writes remove their entries before
// releasing the lock, so a value in the map is always committed.
func (s *eventCacheShard) cached(id [utils.EventKeySize]byte) *cachedEvent {
	if elem := s.entries[id]; elem != nil {
		event := elem.Value.(*cachedEvent)
		if event.value.Data != nil {
			return event
		}
	}
	return nil
}

func (s *eventCacheShard) entry(id [utils.EventKeySize]byte) *list.Element {
	if elem := s.entries[id]; elem != nil {
		return elem
	}
	if s.entries == nil {
		s.entries = make(map[[utils.EventKeySize]byte]*list.Element)
	}
	if len(s.entries) == s.maxEntries {
		s.remove(s.victim())
	}
	elem := s.lru.PushFront(&cachedEvent{key: id, version: &EventVersion{references: new(atomic.Int32)}})
	s.entries[id] = elem
	return elem
}

// Give recently used entries a second chance and prefer evicting entries
// without in-flight references. Read hits only set a bit.
func (s *eventCacheShard) victim() *list.Element {
	oldest := s.lru.Back()
	var unpinned *list.Element
	for elem := oldest; elem != nil; elem = elem.Prev() {
		event := elem.Value.(*cachedEvent)
		if event.version.references.Load() != 0 {
			continue
		}
		if !event.recent.Swap(false) {
			return elem
		}
		if unpinned == nil {
			unpinned = elem
		}
	}
	if unpinned != nil {
		return unpinned
	}
	return oldest
}

func (s *eventCacheShard) remove(elem *list.Element) {
	if elem == nil {
		return
	}
	event := elem.Value.(*cachedEvent)
	delete(s.entries, event.key)
	s.lru.Remove(elem)
}

type eventCacheUpdates map[*eventCacheShard]map[[utils.EventKeySize]byte]eventUpdate

type eventUpdate struct {
	data, receipt             []byte
	writesData, writesReceipt bool
	published                 bool
}

func (c *EventCache) begin(updates eventCacheUpdates) {
	c.revision.Add(1)
	for shard, keys := range updates {
		shard.mu.Lock()
		if shard.pending == nil {
			shard.pending = make(map[[utils.EventKeySize]byte]eventMutation)
		}
		for id := range keys {
			mutation := shard.pending[id]
			if elem := shard.entries[id]; elem != nil {
				mutation.previous = elem.Value.(*cachedEvent)
			}
			mutation.overlap = mutation.writers != 0 || mutation.overlap
			mutation.writers++
			shard.pending[id] = mutation
			shard.remove(shard.entries[id])
		}
		shard.mu.Unlock()
	}
}

func (c *EventCache) finish(updates eventCacheUpdates, committed bool) {
	// Record the write after the DB commit and before clearing pending.
	revision := c.revision.Add(1)
	for shard, keys := range updates {
		shard.mu.Lock()
		refresh := committed && !c.restoring.Load()
		for id, value := range keys {
			slot := shard.writeSlot(id)
			// Commits can acquire shard locks out of revision order.
			if revision > shard.writes[slot].revision {
				write := eventWrite{revision: revision}
				if refresh && value.published && !value.writesReceipt && !shard.pending[id].overlap {
					write.publishedKey, write.published = id, true
				}
				shard.writes[slot] = write
			}
			shard.finish(id, value, refresh)
		}
		shard.mu.Unlock()
	}
}

func (s *eventCacheShard) finish(id [utils.EventKeySize]byte, update eventUpdate, committed bool) {
	mutation := s.pending[id]
	mutation.writers--
	if mutation.writers != 0 {
		s.pending[id] = mutation
		return
	}
	delete(s.pending, id)
	// Concurrent same-key commits can finish in a different order from
	// storage. The next reader safely reloads these keys.
	if !committed || mutation.overlap || mutation.previous == nil {
		return
	}
	previous := mutation.previous
	value, receiptLoaded := previous.value, previous.receiptLoaded
	if update.writesData {
		value.Data = update.data
		if update.published && !update.writesReceipt {
			value.Receipt, receiptLoaded = nil, true
		}
	}
	if value.Data == nil {
		return
	}
	if update.writesReceipt {
		value.Receipt = update.receipt
		receiptLoaded = true
	}
	event := s.entry(id).Value.(*cachedEvent)
	event.version.references = previous.version.references
	event.value, event.receiptLoaded = value, receiptLoaded
}

type eventBatch struct {
	Batch
	cache   *EventCache
	updates eventCacheUpdates
}

func (b *eventBatch) Set(key, value []byte) error {
	if err := b.Batch.Set(key, value); err != nil {
		return err
	}
	b.track(key, value)
	return nil
}

func (b *eventBatch) Delete(key []byte) error {
	if err := b.Batch.Delete(key); err != nil {
		return err
	}
	b.track(key, nil)
	return nil
}

func (b *eventBatch) track(key, value []byte) {
	receiptOwner := eventReceiptOwner(key)
	if receiptOwner != nil {
		key = receiptOwner
	}
	if len(key) != utils.EventKeySize {
		return
	}
	if b.updates == nil {
		b.updates = make(eventCacheUpdates)
	}
	id := [utils.EventKeySize]byte(key)
	shard := b.cache.shard(id)
	keys := b.updates[shard]
	if keys == nil {
		keys = make(map[[utils.EventKeySize]byte]eventUpdate)
		b.updates[shard] = keys
	}
	update := keys[id]
	if receiptOwner != nil {
		update.receipt = bytes.Clone(value)
		update.writesReceipt = true
	} else {
		update.data = nil
		update.writesData = true
		update.published = false
		// Bulk publishes and snapshot writes avoid a second copy.
		if current, _ := b.cache.Lookup(key); value != nil && current.Data != nil {
			update.data = bytes.Clone(value)
		}
	}
	keys[id] = update
}

// SetPublishedEvent stages a new immutable event. The cache can reuse its
// inline receipt after commit without checking storage for an override.
func SetPublishedEvent(b Batch, key, value []byte) error {
	if err := b.Set(key, value); err != nil {
		return err
	}
	if batch, ok := b.(*eventBatch); ok {
		id := [utils.EventKeySize]byte(key)
		keys := batch.updates[batch.cache.shard(id)]
		update := keys[id]
		update.published = true
		keys[id] = update
	}
	return nil
}

func (b *eventBatch) Commit(mode SyncMode) error {
	if len(b.updates) == 0 {
		return b.Batch.Commit(mode)
	}
	b.cache.begin(b.updates)
	err := b.Batch.Commit(mode)
	b.cache.finish(b.updates, err == nil)
	return err
}

func (b *eventBatch) Close() error {
	b.updates = nil
	return b.Batch.Close()
}
