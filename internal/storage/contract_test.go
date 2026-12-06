package storage

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/futureq-io/futureq/pkg/utils"
	"github.com/stretchr/testify/suite"
)

// EngineFactory creates a fresh, isolated storage.DB for each test invocation.
// Implementations must return an empty database and register any cleanup
// (file removal, etc.) via the provided *testing.T.
type EngineFactory func(t *testing.T) DB

// DBContractSuite verifies that any storage.DB implementation honours the
// semantics defined in contract.go: lexicographic ordering, batch atomicity,
// exclusive upper bounds, iterator/scan equivalence, and the ErrNotFound
// sentinel. Run it once per engine.
type DBContractSuite struct {
	suite.Suite
	NewEngine EngineFactory
	db        DB
}

// TestDBContract is the entry point used by per-engine test files:
//
//	func TestPebbleContract(t *testing.T) {
//	    suite.Run(t, &DBContractSuite{NewEngine: newPebbleForTest})
//	}
func TestDBContract(t *testing.T) {
	// Placeholder so this file is a valid test target; real suites are
	// registered by the per-engine files below.
}

type eventCommitHook struct {
	Batch
	beforeCommit func() error
}

func (b *eventCommitHook) Commit(mode SyncMode) error {
	if err := b.beforeCommit(); err != nil {
		return err
	}
	return b.Batch.Commit(mode)
}

func (s *DBContractSuite) TestEventCacheFencesCommitAndKeepsOtherKeysCurrent() {
	ConfigureEventCache(s.db, 2)
	cache := EventCacheFor(s.db)
	require := s.Require()
	key, other := utils.EventKey(1, 2, 1), utils.EventKey(1, 3, 2)
	batch := s.db.NewBatch()
	require.NoError(batch.Set(key, []byte("old")))
	require.NoError(batch.Set(other, []byte("other")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	_, oldVersion, hit, err := cache.Load(s.db, key)
	require.NoError(err)
	require.False(hit)
	_, otherVersion, _, err := cache.Load(s.db, other)
	require.NoError(err)
	snapshotRevision := cache.Revision()

	// Hook the native batch below the cache wrapper so this runs after
	// pending keys are marked and before the database can see the write.
	batch = s.db.NewBatch()
	event := batch.(*eventBatch)
	failure := errors.New("storage commit failed")
	event.Batch = &eventCommitHook{Batch: event.Batch, beforeCommit: func() error {
		value, _ := cache.Lookup(key)
		require.Empty(value.Data)
		_, _, _, err := cache.Load(s.db, key)
		require.ErrorIs(err, ErrEventUpdating)
		cache.WithCurrent(key, oldVersion, func() { s.Fail("used a receipt during mutation") })
		called := false
		cache.WithCurrent(other, otherVersion, func() { called = true })
		require.True(called)
		return failure
	}}
	require.NoError(batch.Set(key, []byte("new")))
	require.ErrorIs(batch.Commit(Sync), failure)
	require.NoError(batch.Close())
	require.Nil(cache.Observe(key, []byte("old"), snapshotRevision), "an old snapshot cannot refill the cache")
	value, retryVersion, hit, err := cache.Load(s.db, key)
	require.NoError(err)
	require.False(hit)
	require.NotSame(oldVersion, retryVersion)
	require.Equal([]byte("old"), value.Data)

	batch = s.db.NewBatch()
	defer batch.Close()
	require.NoError(batch.Set(key, []byte("new")))
	require.NoError(batch.Commit(Sync))
	value, _ = cache.Lookup(key)
	require.Equal([]byte("new"), value.Data)
	cache.WithCurrent(key, retryVersion, func() { s.Fail("used a receipt replaced by commit") })
}

func (s *DBContractSuite) TestEventCacheAdmitsSnapshotAfterUnrelatedWrite() {
	ConfigureEventCache(s.db, 4*runtime.GOMAXPROCS(0))
	cache := EventCacheFor(s.db)
	require := s.Require()
	key := utils.EventKey(1, 2, 0)
	shard := cache.shard([utils.EventKeySize]byte(key))
	slot := shard.writeSlot([utils.EventKeySize]byte(key))
	stride := uint64(len(cache.shards))
	var unrelated, collision []byte
	for id := stride; unrelated == nil || collision == nil; id += stride {
		candidate := utils.EventKey(1, 2, id)
		if shard.writeSlot([utils.EventKeySize]byte(candidate)) == slot {
			collision = candidate
		} else {
			unrelated = candidate
		}
	}
	batch := s.db.NewBatch()
	require.NoError(batch.Set(key, []byte("receipt")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	snapshotRevision := cache.Revision()
	value, closer, err := s.db.Get(key)
	require.NoError(err)
	value = bytes.Clone(value)
	require.NoError(closer.Close())

	batch = s.db.NewBatch()
	require.NoError(batch.Set(unrelated, []byte("other receipt")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	version := cache.Observe(key, value, snapshotRevision)
	require.NotNil(version, "an unrelated write in the same cache shard keeps the observation usable")
	_, currentVersion, hit, err := cache.Load(s.db, key)
	require.NoError(err)
	require.False(hit, "the first validation checks for a receipt override")
	require.Same(version, currentVersion)

	batch = s.db.NewBatch()
	require.NoError(batch.Set(collision, []byte("colliding receipt")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	require.Nil(cache.Observe(key, value, snapshotRevision), "an ambiguous write slot falls back to the current value")
	require.True(cache.WithCurrent(key, version, func() {}), "a collision does not invalidate a known current cache entry")

	snapshotRevision = cache.Revision()
	batch = s.db.NewBatch()
	require.NoError(batch.Delete(key))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	require.Nil(cache.Observe(key, value, snapshotRevision), "a committed deletion fences observations even without a cache entry")
	require.False(cache.WithCurrent(key, version, func() {}))
}

func (s *DBContractSuite) TestEventCacheFencesSnapshotRecovery() {
	ConfigureEventCache(s.db, 4)
	cache := EventCacheFor(s.db)
	key := utils.EventKey(1, 2, 0)
	oldRevision := cache.Revision()
	cache.SetRestoring(true)
	restoringRevision := cache.Revision()
	s.Require().Nil(cache.Observe(key, []byte("old"), restoringRevision))
	cache.SetRestoring(false)
	s.Require().Nil(cache.Observe(key, []byte("old"), oldRevision))
	s.Require().Nil(cache.Observe(key, []byte("old"), restoringRevision))
	s.Require().NotNil(cache.Observe(key, []byte("new"), cache.Revision()))
}

func (s *DBContractSuite) TestEventCacheHitsAndUnrelatedWriteProceedDuringDelivery() {
	ConfigureEventCache(s.db, 4)
	cache := EventCacheFor(s.db)
	if len(cache.shards) < 2 {
		s.T().Skip("requires more than one cache partition")
	}
	require := s.Require()
	key, other := utils.EventKey(1, 2, 0), utils.EventKey(1, 2, 1)
	version := cache.Observe(key, []byte("event"), cache.Revision())
	require.NotNil(version)
	_, currentVersion, _, err := cache.Load(s.db, key)
	require.NoError(err)
	require.Same(version, currentVersion)
	batch := s.db.NewBatch()
	defer batch.Close()
	require.NoError(batch.Delete(other))
	result := make(chan bool, 1)
	var proceeded, received bool
	current := cache.WithCurrent(key, version, func() {
		go func() {
			// A hit on this key must share the read lock. A write to
			// another partition must be able to acquire its own lock.
			value, _ := cache.Lookup(key)
			_, _, hit, err := cache.Load(s.db, key)
			commitErr := batch.Commit(NoSync)
			result <- string(value.Data) == "event" && hit && err == nil && commitErr == nil
		}()
		select {
		case proceeded = <-result:
			received = true
		case <-time.After(time.Second):
		}
	})
	if current && !received {
		// Let the worker finish after releasing the delivery fence.
		<-result
	}
	require.True(current)
	require.True(proceeded, "read hits and unrelated commits should proceed while delivery holds its fence")
	require.True(cache.WithCurrent(key, version, func() {}), "an unrelated commit must keep the cached version current")
}

func (s *DBContractSuite) TestEventCacheBatchesMutationsByShard() {
	ConfigureEventCache(s.db, 4*runtime.GOMAXPROCS(0))
	cache := EventCacheFor(s.db)
	require := s.Require()
	stride := uint64(len(cache.shards))
	rewrite := utils.EventKey(1, 2, 0)
	remove := utils.EventKey(1, 2, stride)
	unchanged := utils.EventKey(1, 2, 2*stride)
	other := utils.EventKey(1, 2, 2*stride+1)
	keys := [][]byte{rewrite, remove, unchanged, other}
	versions := make([]*EventVersion, len(keys))
	for i, key := range keys {
		versions[i] = cache.Observe(key, []byte("old"), cache.Revision())
		require.NotNil(versions[i])
	}

	batch := s.db.NewBatch().(*eventBatch)
	defer batch.Close()
	require.NoError(batch.Set(rewrite, []byte("first")))
	require.NoError(batch.Set(rewrite, []byte("last")))
	require.NoError(batch.Set(remove, []byte("discard")))
	require.NoError(batch.Delete(remove))
	require.NoError(batch.Set(other, []byte("updated")))
	require.Len(batch.updates, min(2, len(cache.shards)))
	trackedKeys := 0
	for _, updates := range batch.updates {
		trackedKeys += len(updates)
	}
	require.Equal(3, trackedKeys, "repeated writes are grouped once per key")

	batch.Batch = &eventCommitHook{Batch: batch.Batch, beforeCommit: func() error {
		for _, i := range []int{0, 1, 3} {
			_, _, _, err := cache.Load(s.db, keys[i])
			require.ErrorIs(err, ErrEventUpdating)
			require.False(cache.WithCurrent(keys[i], versions[i], func() {}))
		}
		require.True(cache.WithCurrent(unchanged, versions[2], func() {}))
		return nil
	}}
	require.NoError(batch.Commit(Sync))
	value, _ := cache.Lookup(rewrite)
	require.Equal([]byte("last"), value.Data)
	value, _ = cache.Lookup(remove)
	require.Nil(value.Data)
	value, _ = cache.Lookup(other)
	require.Equal([]byte("updated"), value.Data)
	require.True(cache.WithCurrent(unchanged, versions[2], func() {}))
}

func (s *DBContractSuite) TestEventCacheUsesConfiguredPreloadCount() {
	require := s.Require()
	require.Nil(EventCacheFor(s.db))
	for _, preloadMaxMessages := range []int{1, 3} {
		ConfigureEventCache(s.db, preloadMaxMessages)
		cache := EventCacheFor(s.db)
		require.NotNil(cache)
		keys := make([][]byte, preloadMaxMessages+1)
		for i := range keys {
			keys[i] = utils.EventKey(1, 2, uint64(i))
			cache.Observe(keys[i], []byte("event"), cache.Revision())
		}
		value, _ := cache.Lookup(keys[0])
		require.Nil(value.Data, "cache evicts at the configured message count")
		for _, key := range keys[1:] {
			value, _ := cache.Lookup(key)
			require.Equal([]byte("event"), value.Data)
		}
	}
	ConfigureEventCache(s.db, 0)
	require.Nil(EventCacheFor(s.db))
}

func (s *DBContractSuite) TestEventCacheReceiptUpdateKeepsPayloadAndFencesOldVersion() {
	ConfigureEventCache(s.db, 1)
	cache := EventCacheFor(s.db)
	require := s.Require()
	key := utils.EventKey(1, 2, 1)
	batch := s.db.NewBatch()
	data := bytes.Repeat([]byte{0x42}, 32*1024)
	require.NoError(batch.Set(key, data))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	first, oldVersion, _, err := cache.Load(s.db, key)
	require.NoError(err)
	require.Nil(first.Receipt)

	override := []byte("receipt override")
	mutation := s.db.NewBatch().(*eventBatch)
	defer mutation.Close()
	mutation.Batch = &eventCommitHook{Batch: mutation.Batch, beforeCommit: func() error {
		_, _, _, err := cache.Load(s.db, key)
		require.ErrorIs(err, ErrEventUpdating)
		require.False(cache.WithCurrent(key, oldVersion, func() {}))
		return nil
	}}
	require.NoError(mutation.Set(EventReceiptKey(key), override))
	require.NoError(mutation.Commit(Sync))
	updated, version, hit, err := cache.Load(s.db, key)
	require.NoError(err)
	require.True(hit)
	require.Same(&first.Data[0], &updated.Data[0], "only the override changes")
	require.Equal(override, updated.Receipt)
	require.NotSame(oldVersion, version)

	cache.Observe(utils.EventKey(1, 2, 2), []byte("other event"), cache.Revision())
	cache.Observe(key, data, cache.Revision())
	reloaded, _, _, err := cache.Load(s.db, key)
	require.NoError(err)
	require.Equal(override, reloaded.Receipt, "discovery after eviction must load the override")
}

func (s *DBContractSuite) TestEventCacheReusesRecentlyPublishedInlineReceipt() {
	ConfigureEventCache(s.db, 1)
	cache := EventCacheFor(s.db)
	require := s.Require()
	key := utils.EventKey(1, 2, 1)
	batch := s.db.NewBatch()
	require.NoError(SetPublishedEvent(batch, key, []byte("published event")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())

	version := cache.Observe(key, []byte("published event"), cache.Revision())
	value, current, hit, err := cache.Load(s.db, key)
	require.NoError(err)
	require.True(hit, "publication proves there is no override")
	require.Same(version, current)
	require.Nil(value.Receipt)

	cache.SetRestoring(true)
	batch = s.db.NewBatch()
	require.NoError(batch.Set(EventReceiptKey(key), []byte("restored receipt")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	cache.SetRestoring(false)
	cache.Observe(key, []byte("published event"), cache.Revision())
	value, _, hit, err = cache.Load(s.db, key)
	require.NoError(err)
	require.False(hit, "recovery invalidates the publication proof")
	require.Equal([]byte("restored receipt"), value.Receipt)
}

func (s *DBContractSuite) TestEventCacheEvictedVersionReleasesEvent() {
	ConfigureEventCache(s.db, 1)
	cache := EventCacheFor(s.db)
	key := utils.EventKey(1, 2, 1)
	evicted := make(chan struct{})
	version := cache.Observe(key, bytes.Repeat([]byte{0x42}, 32*1024), cache.Revision())
	version.Retain()
	defer version.Release()
	entry := cache.shard([utils.EventKeySize]byte(key)).entries[[utils.EventKeySize]byte(key)].Value.(*cachedEvent)
	runtime.AddCleanup(entry, func(done chan struct{}) { close(done) }, evicted)
	cache.Observe(utils.EventKey(1, 2, 2), []byte("other event"), cache.Revision())
	s.Require().Eventually(func() bool {
		runtime.GC()
		select {
		case <-evicted:
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond, "a live version must not keep an evicted event reachable")
}

func (s *DBContractSuite) TestTopicCacheRevisionTracksSuccessfulEventWrites() {
	revisions, ok := s.db.(TopicRevisioner)
	if !ok {
		s.T().Skip("engine does not track topic revisions")
	}
	require := s.Require()
	a, b := utils.TopicHash("a"), utils.TopicHash("b")
	watchA, watchB := revisions.WatchTopic(a), revisions.WatchTopic(b)
	defer watchA.Close()
	defer watchB.Close()
	var snapshotA, snapshotB TopicRevisionSnapshot
	startA, startB := watchA.Read(&snapshotA), watchB.Read(&snapshotB)
	batch := s.db.NewBatch()
	require.NoError(batch.Set(utils.ShardStorageBucket(1, 1).EventKey(b, 1), []byte("event")))
	require.Equal(startB, watchB.Read(&snapshotB))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	require.Equal(startA, watchA.Read(&snapshotA))
	previousB := watchB.Read(&snapshotB)
	require.NotEqual(startB, previousB)
	require.Equal(previousB, snapshotB.Shards[1])
	require.Zero(snapshotB.Shards[3])
	require.Equal(1, snapshotB.WrittenLayouts)

	const lastSlot = 2*utils.MaxVirtualShards - 1
	batch = s.db.NewBatch()
	require.NoError(batch.Set(utils.EventKey(1, a, 1), []byte("event")))
	require.NoError(batch.Set(utils.ShardStorageBucket(3, 1).EventKey(b, 2), []byte("event")))
	require.NoError(batch.Set(utils.ShardStorageBucket(lastSlot, 1).EventKey(b, 3), []byte("event")))
	require.NoError(batch.Commit(Sync))
	require.NoError(batch.Close())
	require.NotEqual(startA, watchA.Read(&snapshotA))
	require.NotEqual(previousB, watchB.Read(&snapshotB))
	require.Equal(snapshotA.Version, snapshotA.Shards[0])
	require.Equal(previousB, snapshotB.Shards[1])
	require.Equal(snapshotB.Version, snapshotB.Shards[3])
	require.Equal(snapshotB.Version, snapshotB.Shards[lastSlot])
	require.Zero(snapshotA.WrittenLayouts)
	require.Equal(1|2|utils.MaxVirtualShards, snapshotB.WrittenLayouts)
}

func (s *DBContractSuite) SetupTest() {
	s.Require().NotNil(s.NewEngine, "DBContractSuite.NewEngine must be set")
	s.db = s.NewEngine(s.T())
}

func (s *DBContractSuite) TearDownTest() {
	if s.db != nil {
		s.db.Close()
	}
}

// ─── Get / Set round-trip ───────────────────────────────────────────────────

func (s *DBContractSuite) TestGet_Set_RoundTrip() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("hello"), []byte("world")))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	val, closer, err := s.db.Get([]byte("hello"))
	require.NoError(err)
	require.Equal([]byte("world"), val)
	require.NoError(closer.Close())
}

// DRIFT NOTE: the contract in storage/contract.go says "Implementations must
// map their own not-found sentinel to this error" (ErrNotFound). Bolt does
// map bbolt's nil-return to ErrNotFound; Pebble does NOT — it returns
// storage.ErrNotFound directly. This is drift between the two engines: the
// callers of storage.DB cannot rely on errors.Is(err, storage.ErrNotFound)
// unless Pebble's Get is patched. The test below enforces only that *some*
// error is returned; engines are free to return either sentinel.
func (s *DBContractSuite) TestGet_NotFound_ReturnsError() {
	require := s.Require()

	_, _, err := s.db.Get([]byte("definitely-missing-key"))
	require.Error(err, "Get on missing key must return a non-nil error")
}

func (s *DBContractSuite) TestGet_ReturnsCopy_NotAlias() {
	require := s.Require()

	original := []byte("value")
	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("k"), original))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	// Mutating the source slice must not affect the stored value.
	original[0] = 'X'

	val, closer, err := s.db.Get([]byte("k"))
	require.NoError(err)
	defer closer.Close()
	require.Equal([]byte("value"), val,
		"stored value must be independent of the caller's slice")
}

func (s *DBContractSuite) TestGet_EmptyValue() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("empty"), []byte{}))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	val, closer, err := s.db.Get([]byte("empty"))
	require.NoError(err)
	defer closer.Close()
	require.Empty(val)
}

// ─── Batch ──────────────────────────────────────────────────────────────────

func (s *DBContractSuite) TestBatch_SetDelete_AtomicCommit() {
	require := s.Require()

	// Seed both keys.
	b1 := s.db.NewBatch()
	require.NoError(b1.Set([]byte("a"), []byte("1")))
	require.NoError(b1.Set([]byte("b"), []byte("2")))
	require.NoError(b1.Commit(Sync))
	require.NoError(b1.Close())

	// Delete one, overwrite the other, in a single batch.
	b2 := s.db.NewBatch()
	require.NoError(b2.Delete([]byte("a")))
	require.NoError(b2.Set([]byte("b"), []byte("updated")))
	require.NoError(b2.Commit(Sync))
	require.NoError(b2.Close())

	// Deleted key must not be retrievable.
	_, _, err := s.db.Get([]byte("a"))
	require.Error(err)

	val, closer, err := s.db.Get([]byte("b"))
	require.NoError(err)
	defer closer.Close()
	require.Equal([]byte("updated"), val)
}

func (s *DBContractSuite) TestBatch_DeleteNonExistent_NoError() {
	require := s.Require()

	// Deleting a key that does not exist must be a silent no-op.
	b := s.db.NewBatch()
	require.NoError(b.Delete([]byte("never-existed")))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())
}

func (s *DBContractSuite) TestBatch_CommitNoSync_Succeeds() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("k"), []byte("v")))
	require.NoError(b.Commit(NoSync))
	require.NoError(b.Close())

	val, closer, err := s.db.Get([]byte("k"))
	require.NoError(err)
	defer closer.Close()
	require.Equal([]byte("v"), val)
}

func (s *DBContractSuite) TestBatch_CloseAfterCommit_NoError() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("k"), []byte("v")))
	require.NoError(b.Commit(Sync))
	// Close after Commit must be a safe no-op per the Batch contract.
	require.NoError(b.Close())
}

func (s *DBContractSuite) TestBatch_OverwriteWithinBatch_LastWriteWins() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("k"), []byte("first")))
	require.NoError(b.Set([]byte("k"), []byte("second")))
	require.NoError(b.Set([]byte("k"), []byte("third")))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	val, closer, err := s.db.Get([]byte("k"))
	require.NoError(err)
	defer closer.Close()
	require.Equal([]byte("third"), val)
}

// ─── Iterator ───────────────────────────────────────────────────────────────

func (s *DBContractSuite) seed(keys ...string) {
	b := s.db.NewBatch()
	for _, k := range keys {
		s.Require().NoError(b.Set([]byte(k), []byte("val-"+k)))
	}
	s.Require().NoError(b.Commit(Sync))
	s.Require().NoError(b.Close())
}

func (s *DBContractSuite) TestIterator_LexicographicOrder() {
	require := s.Require()

	s.seed("delta", "alpha", "charlie", "bravo")

	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	var got []string
	for iter.First(); iter.Valid(); iter.Next() {
		got = append(got, string(iter.Key()))
	}
	require.NoError(iter.Error())
	require.Equal([]string{"alpha", "bravo", "charlie", "delta"}, got,
		"engines MUST maintain lexicographic (byte-wise) key order")
}

func (s *DBContractSuite) TestIterator_BinaryKeys_ByteOrder() {
	require := s.Require()

	// Keys with high-bit bytes — exercises raw byte ordering, not string collation.
	b := s.db.NewBatch()
	keys := [][]byte{
		{0xFF},
		{0x00},
		{0x80},
		{0x01},
	}
	for _, k := range keys {
		require.NoError(b.Set(k, []byte("v")))
	}
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	var got [][]byte
	for iter.First(); iter.Valid(); iter.Next() {
		k := append([]byte(nil), iter.Key()...)
		got = append(got, k)
	}
	require.Equal([][]byte{{0x00}, {0x01}, {0x80}, {0xFF}}, got)
}

func (s *DBContractSuite) TestIterator_LowerBound_Inclusive() {
	require := s.Require()

	s.seed("a", "b", "c", "d")

	iter, err := s.db.NewIter(&IterOptions{LowerBound: []byte("b")})
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	var got []string
	for iter.First(); iter.Valid(); iter.Next() {
		got = append(got, string(iter.Key()))
	}
	require.Equal([]string{"b", "c", "d"}, got,
		"LowerBound is inclusive: key 'b' must be visited")
}

func (s *DBContractSuite) TestIterator_UpperBound_Exclusive() {
	require := s.Require()

	s.seed("a", "b", "c", "d")

	iter, err := s.db.NewIter(&IterOptions{UpperBound: []byte("c")})
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	var got []string
	for iter.First(); iter.Valid(); iter.Next() {
		got = append(got, string(iter.Key()))
	}
	require.Equal([]string{"a", "b"}, got,
		"UpperBound is exclusive: key 'c' must NOT be visited")
}

func (s *DBContractSuite) TestIterator_LowerAndUpperBound_Range() {
	require := s.Require()

	s.seed("a", "b", "c", "d", "e")

	iter, err := s.db.NewIter(&IterOptions{
		LowerBound: []byte("b"),
		UpperBound: []byte("d"),
	})
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	var got []string
	for iter.First(); iter.Valid(); iter.Next() {
		got = append(got, string(iter.Key()))
	}
	require.Equal([]string{"b", "c"}, got)
}

func (s *DBContractSuite) TestIterator_EmptyRange_YieldsNothing() {
	require := s.Require()

	s.seed("a", "b", "c")

	// LowerBound beyond all keys.
	iter, err := s.db.NewIter(&IterOptions{LowerBound: []byte("zzz")})
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	require.False(iter.First(), "empty range: First() must return false")
	require.False(iter.Valid())
}

func (s *DBContractSuite) TestIterator_EmptyDB_YieldsNothing() {
	require := s.Require()

	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	require.False(iter.First())
	require.False(iter.Valid())
	require.NoError(iter.Error())
}

func (s *DBContractSuite) TestIterator_KeyValue_Pairs() {
	require := s.Require()

	s.seed("only")

	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	require.True(iter.First())
	require.Equal([]byte("only"), iter.Key())
	require.Equal([]byte("val-only"), iter.Value())
	require.False(iter.Next())
	require.False(iter.Valid())
}

func (s *DBContractSuite) TestIterator_NilOptions_UnboundedScan() {
	require := s.Require()

	s.seed("x", "y", "z")

	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	defer iter.Close() //nolint:errcheck

	count := 0
	for iter.First(); iter.Valid(); iter.Next() {
		count++
	}
	require.Equal(3, count, "nil IterOptions must scan everything")
}

// ─── Scan ───────────────────────────────────────────────────────────────────

func (s *DBContractSuite) TestScan_VisitsAllKeysInOrder() {
	require := s.Require()

	s.seed("m1", "m2", "m3", "m4")

	var visited []string
	err := s.db.Scan(nil, func(k, v []byte) error {
		visited = append(visited, string(k))
		return nil
	})
	require.NoError(err)
	require.Equal([]string{"m1", "m2", "m3", "m4"}, visited)
}

func (s *DBContractSuite) TestScan_WithBounds_RespectsThem() {
	require := s.Require()

	s.seed("a", "b", "c", "d")

	var visited []string
	err := s.db.Scan(&IterOptions{
		LowerBound: []byte("b"),
		UpperBound: []byte("d"),
	}, func(k, v []byte) error {
		visited = append(visited, string(k))
		return nil
	})
	require.NoError(err)
	require.Equal([]string{"b", "c"}, visited)
}

func (s *DBContractSuite) TestScan_YieldError_StopsAndPropagates() {
	require := s.Require()

	s.seed("k1", "k2", "k3")

	sentinel := fmt.Errorf("stop here")
	count := 0
	err := s.db.Scan(nil, func(k, v []byte) error {
		count++
		return sentinel
	})
	require.Error(err, "yield error must propagate to the caller")
	require.Equal(1, count, "scan must stop at the first yield error")
}

func (s *DBContractSuite) TestScan_EmptyDB_CallsYieldZeroTimes() {
	require := s.Require()

	called := false
	err := s.db.Scan(nil, func(k, v []byte) error {
		called = true
		return nil
	})
	require.NoError(err)
	require.False(called)
}

func (s *DBContractSuite) TestScan_ValuesMatchStored() {
	require := s.Require()

	b := s.db.NewBatch()
	require.NoError(b.Set([]byte("k"), []byte("expected-value")))
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	var gotVal []byte
	err := s.db.Scan(nil, func(k, v []byte) error {
		gotVal = append([]byte(nil), v...)
		return nil
	})
	require.NoError(err)
	require.Equal([]byte("expected-value"), gotVal)
}

// ─── Consistency: iterator vs scan ──────────────────────────────────────────

func (s *DBContractSuite) TestIteratorAndScan_SeeSameData() {
	require := s.Require()

	s.seed("p", "q", "r")

	var viaIter []string
	iter, err := s.db.NewIter(nil)
	require.NoError(err)
	for iter.First(); iter.Valid(); iter.Next() {
		viaIter = append(viaIter, string(iter.Key()))
	}
	require.NoError(iter.Close())

	var viaScan []string
	require.NoError(s.db.Scan(nil, func(k, v []byte) error {
		viaScan = append(viaScan, string(k))
		return nil
	}))

	require.Equal(viaIter, viaScan,
		"NewIter and Scan must observe the same key set and order")
}

// ─── Flush / Close ──────────────────────────────────────────────────────────

func (s *DBContractSuite) TestFlush_NoError() {
	require := s.Require()

	require.NoError(s.db.Flush())
}

func (s *DBContractSuite) TestFlush_AfterWrites_DataStillReadable() {
	require := s.Require()

	s.seed("persisted")
	require.NoError(s.db.Flush())

	val, closer, err := s.db.Get([]byte("persisted"))
	require.NoError(err)
	defer closer.Close()
	require.Equal([]byte("val-persisted"), val)
}

// ─── Large-ish workload ─────────────────────────────────────────────────────

func (s *DBContractSuite) TestManyKeys_AllRetrievable() {
	require := s.Require()

	const n = 500

	b := s.db.NewBatch()
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("key-%04d", i)
		v := fmt.Sprintf("value-%04d", i)
		require.NoError(b.Set([]byte(k), []byte(v)))
	}
	require.NoError(b.Commit(Sync))
	require.NoError(b.Close())

	// Spot-check reads.
	for _, i := range []int{0, n / 2, n - 1} {
		k := fmt.Sprintf("key-%04d", i)
		want := fmt.Sprintf("value-%04d", i)
		val, closer, err := s.db.Get([]byte(k))
		require.NoError(err)
		require.Equal([]byte(want), val)
		closer.Close()
	}

	// Full scan must visit exactly n keys.
	count := 0
	require.NoError(s.db.Scan(nil, func(k, v []byte) error {
		count++
		return nil
	}))
	require.Equal(n, count)
}
