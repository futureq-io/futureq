package storage

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"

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
	key     [utils.EventKeySize]byte
	version *EventVersion
	value   []byte
	recent  atomic.Bool
}

func (e *cachedEvent) touch() {
	if !e.recent.Load() {
		e.recent.Store(true)
	}
}

type eventMutation struct {
	writers    int
	overlap    bool
	references *atomic.Int32
}

// EventCache retains encoded event values across discovery and apply.
// All bytes returned by it are immutable.
type EventCache struct {
	shards            []eventCacheShard
	revision          atomic.Uint64
	restoreRevision   atomic.Uint64
	restoring         atomic.Bool
	observationMu     sync.Mutex
	observations      map[*EventObservation]struct{}
	oldestObservation atomic.Uint64
}

type eventCacheShard struct {
	mu         sync.RWMutex
	entries    map[[utils.EventKeySize]byte]*list.Element
	pending    map[[utils.EventKeySize]byte]eventMutation
	writes     map[[utils.EventKeySize]byte]uint64
	pruneAt    int
	lru        list.List
	maxEntries int
}

func (c *EventCache) shard(id [utils.EventKeySize]byte) *eventCacheShard {
	// Sequential event IDs distribute adjacent publish and dispatch work.
	eventID := binary.BigEndian.Uint64(id[utils.EventKeySize-8:])
	return &c.shards[eventID%uint64(len(c.shards))]
}

// ConfigureEventCache uses the broker's preload message limit. Call it before
// sharing the database with workers. A nonpositive limit disables the cache.
func ConfigureEventCache(db DB, preloadMaxMessages int) {
	var cache *EventCache
	if preloadMaxMessages > 0 {
		n := min(runtime.GOMAXPROCS(0), preloadMaxMessages)
		cache = &EventCache{shards: make([]eventCacheShard, n), observations: make(map[*EventObservation]struct{})}
		cache.oldestObservation.Store(math.MaxUint64)
		for i := range cache.shards {
			shard := &cache.shards[i]
			shard.maxEntries = preloadMaxMessages / n
			if i < preloadMaxMessages%n {
				shard.maxEntries++
			}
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

// EventObservation fences values read from an iterator snapshot.
type EventObservation struct {
	cache    *EventCache
	revision uint64
}

// BeginObservation must run before opening the iterator or shared snapshot.
func (c *EventCache) BeginObservation() *EventObservation {
	c.observationMu.Lock()
	defer c.observationMu.Unlock()
	observation := &EventObservation{cache: c, revision: c.revision.Load()}
	if len(c.observations) == 0 {
		c.oldestObservation.Store(observation.revision)
	}
	c.observations[observation] = struct{}{}
	return observation
}

func (o *EventObservation) Close() {
	c := o.cache
	c.observationMu.Lock()
	defer c.observationMu.Unlock()
	delete(c.observations, o)
	if c.oldestObservation.Load() == o.revision {
		oldest := uint64(math.MaxUint64)
		for active := range c.observations {
			oldest = min(oldest, active.revision)
		}
		c.oldestObservation.Store(oldest)
	}
}

func (o *EventObservation) Observe(key, value []byte) *EventVersion {
	if len(key) != utils.EventKeySize {
		return nil
	}
	c, revision := o.cache, o.revision
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	if c.restoring.Load() || revision < c.restoreRevision.Load() || revision < shard.writes[id] {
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
	if c.restoring.Load() || revision < c.restoreRevision.Load() || revision < shard.writes[id] || shard.pending[id].writers != 0 {
		return nil
	}
	event := shard.entry(id).Value.(*cachedEvent)
	if event.value == nil {
		event.value = owned
	}
	return event.version
}

// Lookup is used by serialized apply. A miss leaves the authoritative read
// to the caller. The returned bytes remain usable even if the entry is evicted.
func (c *EventCache) Lookup(key []byte) []byte {
	if len(key) != utils.EventKeySize {
		return nil
	}
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if !c.restoring.Load() {
		if event := shard.cached(id); event != nil {
			event.touch()
			return event.value
		}
	}
	return nil
}

// Load reserves a per-key version around a cold storage read. A mutation
// during that read invalidates the reservation, even if the commit fails.
func (c *EventCache) Load(db DB, key []byte) ([]byte, *EventVersion, bool, error) {
	if len(key) != utils.EventKeySize {
		return nil, nil, false, ErrNotFound
	}
	id := [utils.EventKeySize]byte(key)
	shard := c.shard(id)
	shard.mu.RLock()
	if !c.restoring.Load() {
		if event := shard.cached(id); event != nil {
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
		return nil, nil, false, ErrEventUpdating
	}
	elem := shard.entry(id)
	event := elem.Value.(*cachedEvent)
	if value := event.value; value != nil {
		event.touch()
		shard.mu.Unlock()
		return value, event.version, true, nil
	}
	shard.mu.Unlock()

	data, closer, err := db.Get(key)
	if err != nil {
		return nil, nil, false, err
	}
	defer closer.Close() //nolint:errcheck
	owned := bytes.Clone(data)

	shard.mu.Lock()
	defer shard.mu.Unlock()
	if c.restoring.Load() || shard.entries[id] != elem {
		return nil, nil, false, ErrEventUpdating
	}
	if event.value == nil {
		event.value = owned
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
			shard.writes, shard.pruneAt = nil, 0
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
		if event.value != nil {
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

type eventCacheUpdates map[*eventCacheShard]map[[utils.EventKeySize]byte][]byte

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
				mutation.references = elem.Value.(*cachedEvent).version.references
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
	// Share the sequence point with BeginObservation. A reader that starts
	// after this point will open its snapshot after the storage commit.
	c.observationMu.Lock()
	revision := c.revision.Add(1)
	c.observationMu.Unlock()
	for shard, keys := range updates {
		shard.mu.Lock()
		refresh := committed && !c.restoring.Load()
		oldest := c.oldestObservation.Load()
		if oldest == math.MaxUint64 {
			clear(shard.writes)
			shard.pruneAt = 0
		} else if len(shard.writes) >= shard.pruneAt {
			for id, lastWrite := range shard.writes {
				if lastWrite <= oldest {
					delete(shard.writes, id)
				}
			}
			shard.pruneAt = 2*len(shard.writes) + 64
		}
		if revision > oldest && shard.writes == nil {
			shard.writes = make(map[[utils.EventKeySize]byte]uint64)
		}
		for id, value := range keys {
			if revision > oldest {
				// Commits can acquire shard locks out of revision order.
				shard.writes[id] = max(shard.writes[id], revision)
			}
			shard.finish(id, value, refresh)
		}
		shard.mu.Unlock()
	}
}

func (s *eventCacheShard) finish(id [utils.EventKeySize]byte, value []byte, committed bool) {
	mutation := s.pending[id]
	mutation.writers--
	if mutation.writers != 0 {
		s.pending[id] = mutation
		return
	}
	delete(s.pending, id)
	// Concurrent same-key commits can finish in a different order from
	// storage. The next reader safely reloads these keys.
	if committed && !mutation.overlap && value != nil {
		event := s.entry(id).Value.(*cachedEvent)
		if mutation.references != nil {
			event.version.references = mutation.references
		}
		event.value = value
	}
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
		keys = make(map[[utils.EventKeySize]byte][]byte)
		b.updates[shard] = keys
	}
	// Only refresh entries previously read into the cache. Bulk publishes
	// and snapshot writes avoid a second copy of their event values.
	if value == nil || b.cache.Lookup(key) == nil {
		keys[id] = nil
	} else {
		keys[id] = bytes.Clone(value)
	}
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
