package storage

import (
	"bytes"
	"container/list"
	"errors"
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
	version EventVersion
	value   []byte
}

type eventMutation struct {
	writers    int
	overlap    bool
	references *atomic.Int32
}

// EventCache retains encoded event values across discovery and apply.
// All bytes returned by it are immutable.
type EventCache struct {
	mu         sync.RWMutex
	entries    map[[utils.EventKeySize]byte]*list.Element
	pending    map[[utils.EventKeySize]byte]eventMutation
	lru        list.List
	maxEntries int
	revision   uint64
	restoring  bool
}

// ConfigureEventCache uses the broker's preload message limit. Call it before
// sharing the database with workers. A nonpositive limit disables the cache.
func ConfigureEventCache(db DB, preloadMaxMessages int) {
	var cache *EventCache
	if preloadMaxMessages > 0 {
		cache = &EventCache{maxEntries: preloadMaxMessages}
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

// Revision is captured before opening a scan snapshot. It is only used to
// admit values from that snapshot. Admitted entries have per-key versions.
func (c *EventCache) Revision() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.revision
}

func (c *EventCache) Observe(key, value []byte, revision uint64) *EventVersion {
	if len(key) != utils.EventKeySize {
		return nil
	}
	id := [utils.EventKeySize]byte(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restoring || c.pending[id].writers != 0 || revision != c.revision {
		return nil
	}
	elem := c.entry(id)
	event := elem.Value.(*cachedEvent)
	if event.value == nil {
		event.value = bytes.Clone(value)
	}
	return &event.version
}

// Lookup is used by serialized apply. A miss leaves the authoritative read
// to the caller. The returned bytes remain usable even if the entry is evicted.
func (c *EventCache) Lookup(key []byte) []byte {
	if len(key) != utils.EventKeySize {
		return nil
	}
	id := [utils.EventKeySize]byte(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restoring || c.pending[id].writers != 0 {
		return nil
	}
	if elem := c.entries[id]; elem != nil {
		c.lru.MoveToFront(elem)
		return elem.Value.(*cachedEvent).value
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
	c.mu.Lock()
	if c.restoring || c.pending[id].writers != 0 {
		c.mu.Unlock()
		return nil, nil, false, ErrEventUpdating
	}
	elem := c.entry(id)
	event := elem.Value.(*cachedEvent)
	if value := event.value; value != nil {
		c.mu.Unlock()
		return value, &event.version, true, nil
	}
	c.mu.Unlock()

	data, closer, err := db.Get(key)
	if err != nil {
		return nil, nil, false, err
	}
	defer closer.Close() //nolint:errcheck

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restoring || c.pending[id].writers != 0 || c.entries[id] != elem {
		return nil, nil, false, ErrEventUpdating
	}
	if event.value == nil {
		event.value = bytes.Clone(data)
		return event.value, &event.version, false, nil
	}
	return event.value, &event.version, false, nil
}

// WithCurrent keeps the version current through enqueue. Commit marks the key
// pending under the same lock before calling the storage engine.
func (c *EventCache) WithCurrent(key []byte, version *EventVersion, use func()) bool {
	id := [utils.EventKeySize]byte(key)
	c.mu.RLock()
	defer c.mu.RUnlock()
	elem := c.entries[id]
	if !c.restoring && c.pending[id].writers == 0 && elem != nil && &elem.Value.(*cachedEvent).version == version {
		use()
		return true
	}
	return false
}

// SetRestoring drops cached events and prevents fills during snapshot recovery.
func (c *EventCache) SetRestoring(restoring bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restoring = restoring
	c.revision++
	clear(c.entries)
	c.lru.Init()
}

func (c *EventCache) entry(id [utils.EventKeySize]byte) *list.Element {
	if elem := c.entries[id]; elem != nil {
		c.lru.MoveToFront(elem)
		return elem
	}
	if c.entries == nil {
		c.entries = make(map[[utils.EventKeySize]byte]*list.Element)
	}
	if len(c.entries) == c.maxEntries {
		c.remove(c.victim())
	}
	elem := c.lru.PushFront(&cachedEvent{key: id, version: EventVersion{references: new(atomic.Int32)}})
	c.entries[id] = elem
	return elem
}

// Prefer evicting unpinned entries. The configured limit still applies
// when every cached event is in flight.
func (c *EventCache) victim() *list.Element {
	oldest := c.lru.Back()
	for elem := oldest; elem != nil; elem = elem.Prev() {
		if elem.Value.(*cachedEvent).version.references.Load() == 0 {
			return elem
		}
	}
	return oldest
}

func (c *EventCache) remove(elem *list.Element) {
	if elem == nil {
		return
	}
	event := elem.Value.(*cachedEvent)
	delete(c.entries, event.key)
	c.lru.Remove(elem)
}

func (c *EventCache) begin(updates map[[utils.EventKeySize]byte][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision++
	if c.pending == nil {
		c.pending = make(map[[utils.EventKeySize]byte]eventMutation)
	}
	for id := range updates {
		mutation := c.pending[id]
		if elem := c.entries[id]; elem != nil {
			mutation.references = elem.Value.(*cachedEvent).version.references
		}
		mutation.overlap = mutation.writers != 0 || mutation.overlap
		mutation.writers++
		c.pending[id] = mutation
		c.remove(c.entries[id])
	}
}

func (c *EventCache) finish(updates map[[utils.EventKeySize]byte][]byte, committed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision++
	for id, value := range updates {
		mutation := c.pending[id]
		mutation.writers--
		if mutation.writers != 0 {
			c.pending[id] = mutation
			continue
		}
		delete(c.pending, id)
		// Concurrent same-key commits can finish in a different order from
		// storage. The next reader safely reloads these keys.
		if committed && !c.restoring && !mutation.overlap && value != nil {
			event := c.entry(id).Value.(*cachedEvent)
			if mutation.references != nil {
				event.version.references = mutation.references
			}
			event.value = value
		}
	}
}

type eventBatch struct {
	Batch
	cache   *EventCache
	updates map[[utils.EventKeySize]byte][]byte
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
		b.updates = make(map[[utils.EventKeySize]byte][]byte)
	}
	id := [utils.EventKeySize]byte(key)
	b.updates[id] = nil
	// Only refresh entries previously read into the cache. Bulk publishes
	// and snapshot writes avoid a second copy of their event values.
	if value != nil && b.cache.Lookup(key) != nil {
		b.updates[id] = bytes.Clone(value)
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
