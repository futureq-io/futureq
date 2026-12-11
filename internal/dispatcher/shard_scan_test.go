package dispatcher

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futureq-io/futureq/internal/config"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	storagepb "github.com/futureq-io/protocol/proto/go/storage"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type ShardScanSuite struct {
	suite.Suite
}

func TestShardScanSuite(t *testing.T) {
	suite.Run(t, new(ShardScanSuite))
}

type parallelScanDB struct {
	storage.DB
	ctx     context.Context
	started chan parallelScanStart
	release map[uint64]chan struct{}
}

type parallelScanStart struct {
	topic    uint64
	snapshot *parallelScanSnapshot
}

type parallelScanSnapshot struct {
	storage.IteratorSnapshot
	db *parallelScanDB
}

func (db *parallelScanDB) NewIteratorSnapshot() storage.IteratorSnapshot {
	return &parallelScanSnapshot{IteratorSnapshot: db.DB.(storage.IteratorSnapshotter).NewIteratorSnapshot(), db: db}
}

func (s *parallelScanSnapshot) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	topic := binary.BigEndian.Uint64(opts.LowerBound[:8])
	select {
	case s.db.started <- parallelScanStart{topic: topic, snapshot: s}:
	case <-s.db.ctx.Done():
		return nil, s.db.ctx.Err()
	}
	select {
	case <-s.db.release[topic]:
		return s.IteratorSnapshot.NewIter(opts)
	case <-s.db.ctx.Done():
		return nil, s.db.ctx.Err()
	}
}

func (s *ShardScanSuite) TestShardScanConcurrencyMultipliesAndWaitingTopicsGetATurn() {
	d, _ := newPipelineTest(&s.Suite)
	d.DiscoveryWorkers, d.ShardWorkers = 3, 2
	d.MaintenanceRecipients = nil
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(topic, _ string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: topic, NodeID: 1}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	db := &parallelScanDB{DB: d.db, ctx: ctx, started: make(chan parallelScanStart, 16), release: make(map[uint64]chan struct{})}
	d.db = db
	hashes := make(map[uint64]string)
	topics := []string{"a", "b", "c", "d"}
	batch := d.db.NewBatch()
	defer batch.Close() //nolint:errcheck
	at := time.Now().Add(-time.Second).UnixMilli()
	value, err := proto.Marshal(&storagepb.StoredMessage{EnqueuedAtUnixMs: at})
	s.Require().NoError(err)
	for _, topic := range topics {
		hash := utils.TopicHash(topic)
		hashes[hash] = topic
		db.release[hash] = make(chan struct{})
		d.hub.Register(topic, topic, "group", make(chan *pb.QueueMessage, 1))
		for slot := 2; slot < 4; slot++ {
			bucket := utils.ShardStorageBucket(slot, utils.CalculateBucket(at, d.TimeBucket))
			s.Require().NoError(batch.Set(bucket.EventKey(hash, uint64(slot)), value))
		}
	}
	s.Require().NoError(batch.Commit(storage.Sync))
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	assert := s.Assert()
	s.T().Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			assert.Fail("dispatcher did not close its shard scans")
		}
	})
	readStart := func() parallelScanStart {
		s.T().Helper()
		select {
		case event := <-db.started:
			return event
		case <-time.After(5 * time.Second):
			s.Require().FailNow("shard scan did not start")
			return parallelScanStart{}
		}
	}
	started := make(map[string][]*parallelScanSnapshot)
	for range 6 {
		event := readStart()
		topic := hashes[event.topic]
		started[topic] = append(started[topic], event.snapshot)
	}
	s.Require().Len(started, 3)
	var waiting, released string
	for _, topic := range topics {
		if len(started[topic]) == 0 {
			waiting = topic
			continue
		}
		released = topic
		s.Require().Len(started[topic], 2)
		s.Require().Same(started[topic][0], started[topic][1], "both shard scans share the topic's snapshot")
	}
	close(db.release[utils.TopicHash(released)])
	var waitingScans []*parallelScanSnapshot
	for len(waitingScans) < 2 {
		event := readStart()
		if hashes[event.topic] == waiting {
			waitingScans = append(waitingScans, event.snapshot)
		}
	}
	s.Require().Same(waitingScans[0], waitingScans[1])
}

type blockedPreloadDB struct {
	*storage.Pebble
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (db *blockedPreloadDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	return db.open(db.Pebble, opts)
}

func (db *blockedPreloadDB) NewIteratorSnapshot() storage.IteratorSnapshot {
	return &blockedPreloadSnapshot{IteratorSnapshot: db.Pebble.NewIteratorSnapshot(), db: db}
}

func (db *blockedPreloadDB) open(source storage.IteratorSource, opts *storage.IterOptions) (storage.Iterator, error) {
	// In the lane with legacy keys, only future preload starts at a
	// complete unsharded key. Due scans use a prefix or a resume bound.
	if len(opts.LowerBound) == utils.EventKeySize && utils.EventShardSlot(opts.LowerBound) == 0 {
		db.once.Do(func() { close(db.started) })
		<-db.ctx.Done()
		return nil, db.ctx.Err()
	}
	return source.NewIter(opts)
}

type blockedPreloadSnapshot struct {
	storage.IteratorSnapshot
	db *blockedPreloadDB
}

func (s *blockedPreloadSnapshot) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	return s.db.open(s.IteratorSnapshot, opts)
}

func (s *ShardScanSuite) TestDueLaneContinuesWhileAnotherLanePreloads() {
	d, _ := newPipelineTest(&s.Suite)
	d.DiscoveryWorkers, d.ShardWorkers = 1, 2
	d.MaintenanceRecipients = nil
	d.PreloadLookahead = time.Minute
	d.PreloadMaxMessages = 16
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local", NodeID: 1}}
	})
	const topic = "orders"
	ch := make(chan *pb.QueueMessage, 4)
	d.hub.Register("local", topic, "workers", ch)
	now := time.Now()
	putShardBudgetPayload(&s.Suite, d, topic, 2, 1, 32, now.Add(time.Second*30))
	putShardBudgetPayload(&s.Suite, d, topic, 3, 2, 32, now.Add(time.Second*30))

	ctx, cancel := context.WithCancel(context.Background())
	db := &blockedPreloadDB{Pebble: d.db.(*storage.Pebble), ctx: ctx, started: make(chan struct{})}
	d.db = db
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	s.T().Cleanup(func() { cancel(); <-done })
	select {
	case <-db.started:
	case <-time.After(3 * time.Second):
		s.Require().FailNow("the first lane did not start future preload")
	}
	for _, id := range []int{3, 4} {
		key := putShardBudgetPayload(&s.Suite, d, topic, 3, id, 32, now.Add(-time.Second))
		select {
		case msg := <-ch:
			s.Require().Equal(key, msg.DeliveryTag)
		case <-time.After(3 * time.Second):
			s.Require().FailNow("the other lane did not complete a new due scan during preload")
		}
	}
}

func (s *ShardScanSuite) TestShardScanRangesCoverOnlyOwnedShards() {
	members := []metadata.ConsumerMember{{ID: "remote", NodeID: 1}, {ID: "local", NodeID: 2}}
	view := InterestView{groups: []localGroup{{
		replica: describeReplica(members, 2, metadata.ShardDistributionConsumerCount),
		local:   []*ConsumerEntry{{ID: "local"}},
	}}}
	lanes := splitShardScans(view, 2, 64)
	s.Require().Len(lanes, 2)
	s.Require().True(lanes[0].rangeKeys.includeLegacy)
	s.Require().False(lanes[1].rangeKeys.includeLegacy)
	for shard := range 64 {
		s.Require().Equal(shard >= 32 && shard < 48, lanes[0].rangeKeys.slots.next(64+shard) == 64+shard)
		s.Require().Equal(shard >= 48, lanes[1].rangeKeys.slots.next(64+shard) == 64+shard)
	}
}

func (s *ShardScanSuite) TestStandaloneShardWorkersDeliverBothRangesFromOneSnapshot() {
	t := s.T()
	require := s.Require()
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.DiscoveryWorkers, d.ShardWorkers = 1, 2
	d.MaintenanceRecipients = nil
	const topic = "orders"
	hash := utils.TopicHash(topic)
	messages := make(chan *pb.QueueMessage, 3)
	d.hub.Register("local", topic, "workers", messages)
	due := time.Now().Add(-time.Second)
	putPipelineEvent(&s.Suite, d, topic, 1, due.UnixMilli()) // slot zero
	first := putShardBudgetPayload(&s.Suite, d, topic, 2, 2, 32, due)
	second := putShardBudgetPayload(&s.Suite, d, topic, 3, 3, 32, due)

	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	db := &parallelScanDB{
		DB: d.db, ctx: ctx,
		started: make(chan parallelScanStart, 16),
		release: map[uint64]chan struct{}{hash: release},
	}
	d.db = db
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("standalone dispatcher did not stop")
		}
	})

	var snapshot *parallelScanSnapshot
	for range 2 {
		select {
		case scan := <-db.started:
			require.Equal(hash, scan.topic)
			if snapshot == nil {
				snapshot = scan.snapshot
			} else {
				require.Same(snapshot, scan.snapshot)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("both shard workers must start before either finishes")
		}
	}
	close(release)

	var tags [][]byte
	for range 2 {
		select {
		case msg := <-messages:
			tags = append(tags, msg.DeliveryTag)
		case <-time.After(5 * time.Second):
			t.Fatal("standalone dispatcher did not deliver both shards")
		}
	}
	require.ElementsMatch([][]byte{first, second}, tags)
}

func (s *ShardScanSuite) TestStandaloneForwardScanRecoversLateInsertThroughRepair() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.hub.Register("local", "orders", "workers", make(chan *pb.QueueMessage, 4))
	d.Limits.WorkTime = time.Second
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	first := putShardBudgetPayload(&s.Suite, d, "orders", 1, 1, 32, now.Add(-time.Second))
	chunk, cursor := scanner.collectTopic("orders", now.UnixMilli(), nil)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(first, chunk.items[0].Key)

	late := putShardBudgetPayload(&s.Suite, d, "orders", 1, 2, 32, now.Add(-2*time.Second))
	next := putShardBudgetPayload(&s.Suite, d, "orders", 1, 3, 32, now.Add(-time.Millisecond))
	cursor.shards.repairAt = now.Add(time.Hour)
	chunk, cursor = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(next, chunk.items[0].Key)

	scanner.skipKeys = func(key [utils.EventKeySize]byte) bool {
		return bytes.Equal(key[:], first) || bytes.Equal(key[:], next)
	}
	cursor.shards.repairAt = now.Add(-time.Second)
	chunk, _ = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(late, chunk.items[0].Key)
}

func (s *ShardScanSuite) TestStandaloneForwardAndRepairShareOneCandidateBudget() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.hub.Register("local", "orders", "workers", make(chan *pb.QueueMessage, 4))
	d.Limits.Candidates, d.Limits.WorkTime = 1, time.Second
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	first := putShardBudgetPayload(&s.Suite, d, "orders", 1, 1, 32, now.Add(-3*time.Second))
	chunk, cursor := scanner.collectTopic("orders", now.UnixMilli(), nil)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(first, chunk.items[0].Key)

	late := putShardBudgetPayload(&s.Suite, d, "orders", 1, 2, 32, now.Add(-4*time.Second))
	next := putShardBudgetPayload(&s.Suite, d, "orders", 1, 3, 32, now.Add(-2*time.Second))
	last := putShardBudgetPayload(&s.Suite, d, "orders", 1, 4, 32, now.Add(-time.Second))
	for _, want := range [][]byte{late, next, first, last} {
		cursor.shards.repairAt = now.Add(-time.Second)
		chunk, cursor = scanner.collectTopic("orders", now.UnixMilli(), cursor)
		s.Require().Len(chunk.items, 1)
		s.Require().Equal(want, chunk.items[0].Key)
	}
}

func (s *ShardScanSuite) TestStandaloneForwardScanPassesFutureKeysInCurrentBucket() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	const topic = "orders"
	d.hub.Register("local", topic, "workers", make(chan *pb.QueueMessage, 4))
	d.TimeBucket = time.Hour
	d.Limits.Examined, d.Limits.WorkTime = 2, time.Second
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	// Pin the keys to one bucket regardless of the wall-clock bucket boundary.
	bucket := utils.ShardStorageBucket(1, utils.CalculateBucket(now.UnixMilli(), d.TimeBucket))
	put := func(id uint64, at time.Time) []byte {
		value, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: at.UnixMilli()})
		s.Require().NoError(err)
		key := bucket.EventKey(utils.TopicHash(topic), id)
		s.Require().NoError(storeProbeEvent(d.db, key, value))
		return key
	}
	future := put(1, now.Add(time.Hour))
	put(2, now.Add(time.Hour))
	due := put(3, now)
	chunk, cursor := scanner.collectTopic(topic, now.UnixMilli(), nil)
	s.Require().Empty(chunk.items)
	cursor.shards.repairAt = now.Add(time.Hour)
	chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(due, chunk.items[0].Key)

	// Make the same key eligible for delivery without waiting for wall time.
	put(1, now)
	cursor.shards.repairAt = now.Add(-time.Second)
	chunk, _ = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(future, chunk.items[0].Key)
}

func (s *ShardScanSuite) TestStandaloneRepairWaitsForConfiguredInterval() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	const topic = "orders"
	d.hub.Register("local", topic, "workers", make(chan *pb.QueueMessage, 4))
	d.Limits.Candidates, d.Limits.WorkTime = 1, time.Second
	d.RepairScanInterval = time.Hour
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	putShardBudgetPayload(&s.Suite, d, topic, 1, 1, 32, now.Add(-3*time.Second))
	chunk, cursor := scanner.collectTopic(topic, now.UnixMilli(), nil)
	s.Require().Equal(chunk.started.Add(d.RepairScanInterval), cursor.shards.repairAt)

	late := putShardBudgetPayload(&s.Suite, d, topic, 1, 2, 32, now.Add(-4*time.Second))
	next := putShardBudgetPayload(&s.Suite, d, topic, 1, 3, 32, now.Add(-2*time.Second))
	chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(next, chunk.items[0].Key)

	cursor.shards.repairAt = now
	chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(late, chunk.items[0].Key)
	s.Require().Equal(chunk.started.Add(d.RepairScanInterval), cursor.shards.repairAt)

	// Forward discovery uses this pass's only slot. The sweep remains active
	// and can repair without waiting for another interval.
	last := putShardBudgetPayload(&s.Suite, d, topic, 1, 4, 32, now.Add(-time.Second))
	cursor.shards.repairAt = now
	chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(last, chunk.items[0].Key)
	s.Require().Equal(chunk.started.Add(d.RepairScanInterval), cursor.shards.repairAt)
	chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	chunk, _ = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Empty(chunk.items)
}

func (s *ShardScanSuite) TestStandaloneRepairSweepVisitsSixteenShardsWithoutAnotherInterval() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	const topic = "orders"
	d.hub.Register("local", topic, "workers", make(chan *pb.QueueMessage, 16))
	d.RepairScanInterval, d.RepairScanWorkBudget, d.Limits.WorkTime = time.Hour, time.Second, time.Second
	now := time.Now()
	for slot := 16; slot < 32; slot++ {
		putShardBudgetPayload(&s.Suite, d, topic, slot, slot, 32, now.Add(-time.Second))
	}
	scanner := d.newDiscoveryScanner()
	chunk, cursor := scanner.collectTopic(topic, now.UnixMilli(), nil)
	s.Require().Len(chunk.items, 16)
	var late [][]byte
	for slot := 16; slot < 32; slot++ {
		late = append(late, putShardBudgetPayload(&s.Suite, d, topic, slot, slot+16, 32, now.Add(-2*time.Second)))
	}
	scanner.skipKeys = func(key [utils.EventKeySize]byte) bool {
		return binary.BigEndian.Uint64(key[utils.EventKeySize-8:]) < 32
	}
	scanner.limits.Examined = 2 // one late key and one previously discovered key
	cursor.shards.repairAt = now
	var repaired [][]byte
	for range 16 {
		chunk, cursor = scanner.collectTopic(topic, now.UnixMilli(), cursor)
		for _, item := range chunk.items {
			repaired = append(repaired, item.Key)
		}
	}
	s.Require().Equal(late, repaired)
	s.Require().Empty(cursor.shards.repairPending)
	s.Require().True(time.Now().Before(cursor.shards.repairAt))
}

type repairIteratorCounter struct {
	*storage.Pebble
	opened int
}

func (db *repairIteratorCounter) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	db.opened++
	return db.Pebble.NewIter(opts)
}

func (s *ShardScanSuite) TestStandaloneRepairSkipsKnownEmptyShardUntilWrite() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.hub.Register("worker", "orders", "workers", make(chan *pb.QueueMessage, 4))
	d.RepairScanInterval, d.RepairScanWorkBudget, d.Limits.WorkTime = time.Hour, time.Second, time.Second
	db := &repairIteratorCounter{Pebble: d.db.(*storage.Pebble)}
	d.db = db
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	first := putShardBudgetPayload(&s.Suite, d, "orders", 1, 1, 32, now.Add(-time.Second))
	chunk, cursor := scanner.collectTopic("orders", now.UnixMilli(), nil)
	defer cursor.close()
	s.Require().Len(chunk.items, 1)

	batch := db.NewBatch()
	s.Require().NoError(batch.Delete(first))
	s.Require().NoError(batch.Commit(storage.Sync))
	s.Require().NoError(batch.Close())
	cursor.shards.repairAt = now
	chunk, cursor = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Empty(chunk.items)
	s.Require().True(cursor.shards.state[1].repairEmpty)

	db.opened = 0
	cursor.shards.repairAt = now
	chunk, cursor = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Empty(chunk.items)
	s.Require().Zero(db.opened, "repair skips unchanged empty ranges")

	late := putShardBudgetPayload(&s.Suite, d, "orders", 1, 2, 32, now.Add(-2*time.Second))
	cursor.shards.repairAt = now
	chunk, _ = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(late, chunk.items[0].Key)
}

func (s *ShardScanSuite) TestStandaloneRepairNotificationsWakeIdleDiscovery() {
	for _, reason := range []string{"publish", "timeout"} {
		s.Run(reason, func() {
			d, _ := newPipelineTest(&s.Suite)
			d.hub.EnableStandaloneShardScans()
			d.interval, d.RepairScanInterval = time.Hour, time.Hour
			const topic = "orders"
			messages := make(chan *pb.QueueMessage, 4)
			d.hub.Register("local", topic, "workers", messages)
			now := time.Now()
			first := putShardBudgetPayload(&s.Suite, d, topic, 1, 1, 32, now.Add(-time.Second))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); d.Run(ctx) }()
			s.T().Cleanup(func() { cancel(); <-done })
			receive := func(want []byte) {
				select {
				case message := <-messages:
					s.Require().Equal(want, message.DeliveryTag)
				case <-time.After(2 * time.Second):
					s.T().Fatal("delivery did not wake before the periodic scan")
				}
			}
			receive(first)
			if reason == "timeout" {
				d.hub.ExpireInFlight(now.Add(time.Hour))
				receive(first)
			} else {
				late := putShardBudgetPayload(&s.Suite, d, topic, 1, 2, 32, now.Add(-2*time.Second))
				d.hub.NotifyRepair(late)
				receive(late)
			}
		})
	}
}

func (s *ShardScanSuite) TestStandaloneRepairLeavesForwardKeyBudget() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	const topic = "orders"
	d.hub.Register("local", topic, "workers", make(chan *pb.QueueMessage, 4))
	d.Limits.Examined, d.Limits.Candidates = 1, 2
	scanner := d.newDiscoveryScanner()
	now := time.Now()
	first := putShardBudgetPayload(&s.Suite, d, topic, 1, 1, 32, now.Add(-time.Second))
	chunk, cursor := scanner.collectTopic(topic, now.UnixMilli(), nil)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(first, chunk.items[0].Key)

	late := putShardBudgetPayload(&s.Suite, d, topic, 1, 2, 32, now.Add(-2*time.Second))
	next := putShardBudgetPayload(&s.Suite, d, topic, 1, 3, 32, now.Add(-time.Millisecond))
	cursor.shards.repairAt = now
	chunk, _ = scanner.collectTopic(topic, now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 2)
	s.Require().Equal(late, chunk.items[0].Key)
	s.Require().Equal(next, chunk.items[1].Key)
}

func (s *ShardScanSuite) TestStandaloneRepairPreservesNotificationDuringSnapshot() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.RepairScanInterval = time.Hour
	const topic = "orders"
	hash := utils.TopicHash(topic)
	d.hub.Register("local", topic, "workers", make(chan *pb.QueueMessage, 4))
	d.hub.watchRepair(hash)
	view := d.hub.InterestView(topic)
	owner := &topicPreload{epoch: view.Epoch, assignmentEpoch: view.assignmentEpoch, repairWatch: true}
	owner.planShardScans(view, 2, 2)
	now := time.Now()
	for i := range owner.shardScans {
		lane := &owner.shardScans[i]
		putShardBudgetPayload(&s.Suite, d, topic, i+2, i+1, 32, now.Add(-time.Second))
		scanner := d.newDiscoveryScanner()
		scanner.shards = &lane.rangeKeys
		_, cursor := scanner.collectTopic(topic, now.UnixMilli(), nil)
		lane.cursor = *cursor
		s.T().Cleanup(cursor.close)
	}
	late := putShardBudgetPayload(&s.Suite, d, topic, 2, 3, 32, now.Add(-2*time.Second))
	d.hub.NotifyRepair(late)
	base := discoveryJob{topic: topic, owner: owner, dueSlots: 4}
	jobs := d.shardDiscoveryJobs(base, now)
	s.Require().Len(jobs, 2)

	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	blocked := &parallelScanDB{
		DB: d.db, ctx: ctx, started: make(chan parallelScanStart, 16),
		release: map[uint64]chan struct{}{hash: release},
	}
	d.db = blocked
	results := make(chan discoveryResult, len(jobs))
	done := make(chan struct{})
	go func() { defer close(done); d.runDiscoveryPass(ctx, jobs, results) }()
	s.T().Cleanup(func() { cancel(); <-done })
	select {
	case <-blocked.started:
	case <-time.After(2 * time.Second):
		s.T().Fatal("discovery did not open its snapshot")
	}
	during := putShardBudgetPayload(&s.Suite, d, topic, 2, 4, 32, now.Add(-3*time.Second))
	d.hub.NotifyRepair(during)
	close(release)
	var repaired [][]byte
	for range jobs {
		select {
		case result := <-results:
			for _, item := range result.chunk.items {
				repaired = append(repaired, item.Key)
			}
		case <-time.After(2 * time.Second):
			s.T().Fatal("discovery did not finish")
		}
	}
	s.Require().Equal([][]byte{late}, repaired)
	pending, slot := d.hub.takeRepair(hash, owner.shardScans[0].rangeKeys.slots, time.Time{})
	s.Require().Equal(2, slot)
	s.Require().Equal(during, pending.first[:])
}

func (s *ShardScanSuite) TestStandaloneRepairCoalescesPendingRangesInOrder() {
	d, _ := newPipelineTest(&s.Suite)
	hash := utils.TopicHash("orders")
	d.hub.watchRepair(hash)
	slots := shardSlotRanges{{first: 2, end: 4}}
	first := utils.ShardStorageBucket(3, 1).EventKey(hash, 1)
	last := utils.ShardStorageBucket(3, 1).EventKey(hash, 3)
	other := utils.ShardStorageBucket(2, 1).EventKey(hash, 2)
	d.hub.NotifyRepair(last)
	d.hub.NotifyRepair(other, first)
	work, slot := d.hub.takeRepair(hash, slots, time.Time{})
	s.Require().Equal(3, slot)
	s.Require().Equal(first, work.first[:])
	s.Require().Equal(last, work.last[:])

	// A notification for an active range gets a new place in line.
	d.hub.NotifyRepair(last)
	_, slot = d.hub.takeRepair(hash, slots, time.Time{})
	s.Require().Equal(2, slot)
	work, slot = d.hub.takeRepair(hash, slots, time.Time{})
	s.Require().Equal(3, slot)
	s.Require().Equal(last, work.first[:])
}

func (s *ShardScanSuite) TestStandaloneRepairPrioritizesOldestDueBucket() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.EnableStandaloneShardScans()
	d.hub.Register("worker", "orders", "workers", make(chan *pb.QueueMessage, 4))
	d.RepairScanInterval, d.RepairScanWorkBudget, d.Limits.WorkTime = time.Hour, time.Second, time.Second
	d.Limits.Candidates = 2
	now := time.Now()
	newer := putShardBudgetPayload(&s.Suite, d, "orders", 2, 1, 32, now.Add(-time.Second))
	older := putShardBudgetPayload(&s.Suite, d, "orders", 3, 2, 32, now.Add(-time.Minute))
	scanner := d.newDiscoveryScanner()
	chunk, cursor := scanner.collectTopic("orders", now.UnixMilli(), nil)
	defer cursor.close()
	s.Require().Len(chunk.items, 2)

	cursor.shards.repairAt = now
	chunk, _ = scanner.collectTopic("orders", now.UnixMilli(), cursor)
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(older, chunk.items[0].Key, "the bounded sweep visits the older shard first")

	hash := utils.TopicHash("orders")
	d.hub.watchRepair(hash)
	d.hub.NotifyRepair(newer)
	d.hub.NotifyRepair(older)
	pending, slot := d.hub.takeRepair(hash, shardSlotRanges{{first: 2, end: 4}}, time.Time{})
	s.Require().Equal(3, slot, "due time precedes notification order")
	s.Require().Equal(older, pending.first[:])
}

func (s *ShardScanSuite) TestShardScansFindDueAndFutureKeysInBothRanges() {
	d, _ := newPipelineTest(&s.Suite)
	d.Limits.WorkTime, d.PreloadLookahead = time.Second, time.Minute
	d.hub.SetLocalReplica(2)
	d.hub.SetGroupMembership(func(_, _ string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "remote", NodeID: 1}, {ID: "local", NodeID: 2}}
	})
	d.hub.Register("local", "orders", "group", make(chan *pb.QueueMessage, 1))
	now := time.Now()
	hash := utils.TopicHash("orders")
	batch := d.db.NewBatch()
	defer batch.Close() //nolint:errcheck
	for id, shard := range []int{7, 36, 52} {
		for i, due := range []time.Time{now.Add(-time.Second), now.Add(30 * time.Second)} {
			value, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", EnqueuedAtUnixMs: due.UnixMilli()})
			s.Require().NoError(err)
			bucket := utils.CalculateBucket(due.UnixMilli(), d.TimeBucket)
			key := utils.ShardStorageBucket(64+shard, bucket).EventKey(hash, uint64(id*2+i+1))
			s.Require().NoError(batch.Set(key, value))
		}
	}
	s.Require().NoError(batch.Commit(storage.Sync))
	view := d.hub.InterestView("orders")
	owner := &topicPreload{epoch: view.Epoch, shardScans: splitShardScans(view, 2, 64)}
	jobs := d.shardDiscoveryJobs(discoveryJob{topic: "orders", owner: owner, cursor: scanCursor{epoch: view.Epoch}, dueSlots: 4, futureSlots: 4}, now)
	s.Require().Len(jobs, 2)
	s.Require().Equal(d.Limits.Examined, jobs[0].examined+jobs[1].examined)
	s.Require().Equal(d.Limits.Bytes, jobs[0].bytes+jobs[1].bytes)
	results := make(chan discoveryResult, len(jobs))
	d.runDiscoveryPass(context.Background(), jobs, results)
	for range jobs {
		result := <-results
		wantSlot := []int{64 + 36, 64 + 52}[result.job.shardLane]
		s.Require().Len(result.chunk.items, 1)
		s.Require().Len(result.future, 1)
		s.Require().Equal(wantSlot, utils.EventShardSlot(result.chunk.items[0].Key))
		s.Require().Equal(wantSlot, utils.EventShardSlot(result.future[0].key[:]))
	}
}

type countedShardDB struct {
	storage.DB
	steps, seeks int
}

type countedShardIterator struct {
	storage.Iterator
	db *countedShardDB
}

func (db *countedShardDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	iter, err := db.DB.NewIter(opts)
	if err != nil {
		return nil, err
	}
	return &countedShardIterator{Iterator: iter, db: db}, nil
}

func (i *countedShardIterator) Next() bool {
	i.db.steps++
	return i.Iterator.Next()
}

func (i *countedShardIterator) SeekGE(key []byte) bool {
	i.db.seeks++
	return i.Iterator.SeekGE(key)
}

func (s *ShardScanSuite) TestVirtualShardDiscoverySkipsRemoteKeys() {
	require := s.Require()
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			var db storage.DB
			var err error
			if engine == "pebble" {
				db, err = storage.NewPebble(config.Pebble{Mode: "memory"}, zap.NewNop())
			} else {
				db, err = storage.NewBoltDB(config.Bolt{File: filepath.Join(s.T().TempDir(), "events.db")})
			}
			require.NoError(err)
			s.T().Cleanup(func() { require.NoError(db.Close()) })
			counted := &countedShardDB{DB: db}
			wake := make(chan struct{}, 1)
			hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), wake)
			hub.SetLocalReplica(2)
			hub.SetGroupMembership(func(_, _ string) []metadata.ConsumerMember {
				return []metadata.ConsumerMember{{ID: "a", NodeID: 1}, {ID: "b", NodeID: 1}, {ID: "local", NodeID: 2}}
			})
			hub.Register("local", "orders", "workers", make(chan *pb.QueueMessage, 1))
			d := NewDispatcher(counted, hub, nil, time.Millisecond, time.Second, wake, zap.NewNop())
			d.TimeBucket = time.Second
			d.Limits.Candidates, d.Limits.Examined = 1024, 1024
			d.Limits.WorkTime = time.Second
			d.PreloadMaxMessages, d.PreloadLookahead = 1024, time.Minute
			now := time.Now().Truncate(time.Second).UnixMilli()
			hash := utils.TopicHash("orders")
			batch := db.NewBatch()
			defer batch.Close() //nolint:errcheck
			var dueKeys, futureKeys []string
			id := uint64(0)
			for _, layout := range []struct{ count, firstLocal int }{{32, 21}, {64, 42}} {
				// Two workers on replica 1 and one on replica 2 yield the high
				// 11/22 shards on replica 2 for these two layouts.
				count, firstLocal := layout.count, layout.firstLocal
				for ordinal := 0; ordinal < count; ordinal++ {
					for message := 0; message < 20; message++ {
						at := now - 1000
						if message >= 8 {
							at = now + 1000
						}
						if message >= 12 {
							at = now + 120000
						}
						value, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", EnqueuedAtUnixMs: at})
						require.NoError(err)
						id++
						packed := utils.ShardStorageBucket(count+ordinal, utils.CalculateBucket(at, d.TimeBucket))
						key := packed.EventKey(hash, id)
						require.NoError(batch.Set(key, value))
						if ordinal >= firstLocal && message < 8 {
							dueKeys = append(dueKeys, string(key))
						} else if ordinal >= firstLocal && message < 12 {
							futureKeys = append(futureKeys, string(key))
						}
					}
				}
			}
			require.NoError(batch.Commit(storage.Sync))
			scanner := d.newDiscoveryScanner()
			scanner.checkPrepareSize = false
			chunk, cursor := scanner.collectTopic("orders", now, nil)
			defer cursor.close()
			actual := make([]string, 0, len(chunk.items))
			for _, item := range chunk.items {
				actual = append(actual, string(item.Key))
			}
			require.Len(actual, len(dueKeys))
			for i, key := range actual {
				require.Equal(dueKeys[i], key)
			}
			require.Less(counted.steps+counted.seeks, 96*8/2, "discovery should skip most of the 768 due keys")
			s.T().Logf("due discovery found %d keys with %d Next calls and %d seeks", len(actual), counted.steps, counted.seeks)
			counted.steps, counted.seeks = 0, 0
			preload := &topicPreload{}
			_, exhausted := scanner.preloadTopic("orders", preload, hub.InterestView("orders"), now, d.PreloadMaxMessages)
			require.True(exhausted)
			actual = actual[:0]
			for _, item := range preload.items {
				actual = append(actual, string(item.key[:]))
			}
			require.ElementsMatch(futureKeys, actual)
			require.Less(counted.steps+counted.seeks, 96*4, "preload should skip remote and out-of-window keys")
		})
	}
}

type slowLayoutProbeDB struct {
	storage.DB
	ctx    context.Context
	writes uint64
}

func (db *slowLayoutProbeDB) CacheRevision() uint64 {
	return db.DB.(storage.CacheRevisioner).CacheRevision()
}

func (db *slowLayoutProbeDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	if len(opts.LowerBound) >= 8 {
		hash := binary.BigEndian.Uint64(opts.LowerBound[:8])
		if bytes.Equal(opts.LowerBound, shardScanBound(hash, 1)) && bytes.Equal(opts.UpperBound, topicScanEnd(hash)) {
			// With one discovery worker, each probe outlasts the other
			// topic's refresh interval and changes its observed revision.
			timer := time.NewTimer(18 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-db.ctx.Done():
				return nil, db.ctx.Err()
			}
			db.writes++
			key := utils.EventKey(0, utils.TopicHash("unrelated"), db.writes)
			if err := storeProbeEvent(db.DB, key, nil); err != nil {
				return nil, err
			}
		}
	}
	return db.DB.NewIter(opts)
}

func storeProbeEvent(db storage.DB, key, value []byte) error {
	batch := db.NewBatch()
	defer batch.Close() //nolint:errcheck
	if err := batch.Set(key, value); err != nil {
		return err
	}
	return batch.Commit(storage.NoSync)
}

func (s *ShardScanSuite) TestSlowLayoutRefreshesAllowDueDeliveryOnBothTopics() {
	d, _ := newPipelineTest(&s.Suite)
	d.DiscoveryWorkers, d.ShardWorkers = 1, 1
	d.interval = 5 * time.Millisecond
	d.MaintenanceRecipients = nil
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(topic, _ string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: topic, NodeID: 1}}
	})
	streams := make(map[string]chan *pb.QueueMessage)
	due := time.Now().Add(-time.Second).UnixMilli()
	bucket := utils.ShardStorageBucket(2, utils.CalculateBucket(due, d.TimeBucket))
	for _, topic := range []string{"a", "b"} {
		streams[topic] = make(chan *pb.QueueMessage, 1)
		d.hub.Register(topic, topic, "group", streams[topic])
		value, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: due})
		s.Require().NoError(err)
		s.Require().NoError(storeProbeEvent(d.db, bucket.EventKey(utils.TopicHash(topic), 1), value))
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.db = &slowLayoutProbeDB{DB: d.db, ctx: ctx}
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	s.T().Cleanup(func() { cancel(); <-done })
	for _, topic := range []string{"a", "b"} {
		s.Require().Equal(topic, receiveReplicaMessage(&s.Suite, streams[topic]).Topic)
	}
}

type failingLayoutProbeDB struct {
	storage.DB
	hash     uint64
	probes   atomic.Int32
	dueScans atomic.Int32
}

func (db *failingLayoutProbeDB) CacheRevision() uint64 {
	return db.DB.(storage.CacheRevisioner).CacheRevision()
}

func (db *failingLayoutProbeDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	if bytes.Equal(opts.LowerBound, shardScanBound(db.hash, 1)) && bytes.Equal(opts.UpperBound, topicScanEnd(db.hash)) {
		if attempt := db.probes.Add(1); attempt == 2 || attempt == 3 {
			return nil, errors.New("transient layout probe error")
		}
	} else {
		db.dueScans.Add(1)
	}
	return db.DB.NewIter(opts)
}

func (s *ShardScanSuite) TestFailedLayoutRefreshesRetryWhileKnownShardsAreIdle() {
	d, _ := newPipelineTest(&s.Suite)
	d.DiscoveryWorkers, d.ShardWorkers = 1, 1
	d.interval = 5 * time.Millisecond
	d.Limits.WorkTime = time.Second
	d.PreloadLookahead = 0
	d.MaintenanceRecipients = nil
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local", NodeID: 1}}
	})
	const topic = "orders"
	stream := make(chan *pb.QueueMessage, 1)
	d.hub.Register("local", topic, "group", stream)
	db := &failingLayoutProbeDB{DB: d.db, hash: utils.TopicHash(topic)}
	d.db = db
	put := func(slot int, id uint64, at time.Time) []byte {
		s.T().Helper()
		bucket := utils.ShardStorageBucket(slot, utils.CalculateBucket(at.UnixMilli(), d.TimeBucket))
		key := bucket.EventKey(db.hash, id)
		value, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: at.UnixMilli()})
		s.Require().NoError(err)
		s.Require().NoError(storeProbeEvent(db, key, value))
		return key
	}
	put(2, 1, time.Now().Add(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	s.T().Cleanup(func() { cancel(); <-done })
	s.Require().Eventually(func() bool {
		return db.probes.Load() == 1 && db.dueScans.Load() >= 6
	}, time.Second, time.Millisecond, "initial due scan through the known layout")
	target := put(4, 2, time.Now().Add(-time.Second))
	s.Require().Equal(target, receiveReplicaMessage(&s.Suite, stream).DeliveryTag)
	s.Require().GreaterOrEqual(db.probes.Load(), int32(4), "retry succeeded after two probe errors without another write")
}

type countedTopicRevisionDB struct {
	storage.DB
	hash   uint64
	opens  atomic.Int32
	probes atomic.Int32
}

func (db *countedTopicRevisionDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	db.opens.Add(1)
	if bytes.Equal(opts.LowerBound, shardScanBound(db.hash, 1)) && bytes.Equal(opts.UpperBound, topicScanEnd(db.hash)) {
		db.probes.Add(1)
	}
	return db.DB.NewIter(opts)
}

func (db *countedTopicRevisionDB) WatchTopic(hash uint64) *storage.TopicRevision {
	return db.DB.(storage.TopicRevisioner).WatchTopic(hash)
}

func (s *ShardScanSuite) TestFutureOnlyShardIdleHintsSurviveUnrelatedWrites() {
	d, _ := newPipelineTest(&s.Suite)
	d.Limits.Examined, d.Limits.WorkTime = 256, time.Second
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local", NodeID: 1}}
	})
	const topic = "orders"
	d.hub.Register("local", topic, "group", make(chan *pb.QueueMessage, 1))
	hash := utils.TopicHash(topic)
	db := &countedTopicRevisionDB{DB: d.db, hash: hash}
	d.db = db
	now := time.Now().UnixMilli()
	future := now + time.Hour.Milliseconds()
	futureValue, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: future})
	s.Require().NoError(err)
	for shard := range 64 {
		bucket := utils.ShardStorageBucket(64+shard, utils.CalculateBucket(future, d.TimeBucket))
		s.Require().NoError(storeProbeEvent(db, bucket.EventKey(hash, uint64(shard+1)), futureValue))
	}
	s.Require().Empty(d.collectTopic(topic, now).items)
	s.Require().Positive(db.opens.Load())
	opens := db.opens.Load()
	for i := range 3 {
		key := utils.EventKey(0, utils.TopicHash("unrelated"), uint64(i+1))
		s.Require().NoError(storeProbeEvent(db, key, nil))
		s.Require().Empty(d.collectTopic(topic, now+int64(i+1)).items)
		s.Require().Equal(opens, db.opens.Load(), "no iterators needed while the topic's idle hints are valid")
	}
	futureKey := utils.ShardStorageBucket(127, utils.CalculateBucket(future, d.TimeBucket)).EventKey(hash, 65)
	s.Require().NoError(storeProbeEvent(db, futureKey, futureValue))
	s.Require().Empty(d.collectTopic(topic, now+4).items)
	s.Require().EqualValues(2, db.opens.Load()-opens, "only the affected shard may open iterators")
	dueValue, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: now})
	s.Require().NoError(err)
	key := utils.ShardStorageBucket(127, utils.CalculateBucket(now, d.TimeBucket)).EventKey(hash, 66)
	s.Require().NoError(storeProbeEvent(db, key, dueValue))
	items := d.collectTopic(topic, now+5).items
	s.Require().Len(items, 1)
	s.Require().Equal(key, items[0].Key)
}

func (s *ShardScanSuite) TestLayoutPlanUpdatesFromWritesWithoutAnotherProbe() {
	d, _ := newPipelineTest(&s.Suite)
	d.DiscoveryWorkers, d.ShardWorkers = 1, 1
	d.interval = 5 * time.Millisecond
	d.Limits.WorkTime = time.Second
	d.PreloadLookahead = 0
	d.MaintenanceRecipients = nil
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local", NodeID: 1}}
	})
	const topic = "orders"
	stream := make(chan *pb.QueueMessage, 1)
	d.hub.Register("local", topic, "group", stream)
	db := &countedTopicRevisionDB{DB: d.db, hash: utils.TopicHash(topic)}
	d.db = db
	put := func(slot int, id uint64, at time.Time) []byte {
		s.T().Helper()
		bucket := utils.ShardStorageBucket(slot, utils.CalculateBucket(at.UnixMilli(), d.TimeBucket))
		key := bucket.EventKey(db.hash, id)
		value, err := proto.Marshal(&storagepb.StoredMessage{Topic: topic, EnqueuedAtUnixMs: at.UnixMilli()})
		s.Require().NoError(err)
		s.Require().NoError(storeProbeEvent(db, key, value))
		return key
	}
	future := time.Now().Add(time.Hour)
	put(2, 1, future)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	s.T().Cleanup(func() { cancel(); <-done })
	s.Require().Eventually(func() bool { return db.opens.Load() >= 7 }, time.Second, time.Millisecond)
	s.Require().EqualValues(1, db.probes.Load())
	for i := range 10 {
		before := db.opens.Load()
		put(2, uint64(i+2), future)
		s.Require().Eventually(func() bool { return db.opens.Load() >= before+2 }, time.Second, time.Millisecond)
		s.Require().EqualValues(2, db.opens.Load()-before)
	}
	// Introduce a four-shard layout while the two-shard layout still has data.
	newKey := put(4, 12, time.Now().Add(-time.Second))
	s.Require().Equal(newKey, receiveReplicaMessage(&s.Suite, stream).DeliveryTag)
	oldKey := put(2, 13, time.Now().Add(-time.Second))
	s.Require().Equal(oldKey, receiveReplicaMessage(&s.Suite, stream).DeliveryTag)
	s.Require().EqualValues(1, db.probes.Load())
}

func (s *ShardScanSuite) TestDiscoveryChecksOneReservationPerGroupAndEachUniversal() {
	d, _ := newPipelineTest(&s.Suite)
	const topic = "orders"
	first := &ConsumerEntry{ID: "first", Topic: topic, Group: "group"}
	second := &ConsumerEntry{ID: "second", Topic: topic, Group: "group"}
	other := &ConsumerEntry{ID: "other", Topic: topic, Group: "other-group"}
	universal := &ConsumerEntry{ID: "universal", Topic: topic}
	view := InterestView{
		groups:    []localGroup{{consumers: []*ConsumerEntry{first, second}}, {consumers: []*ConsumerEntry{other}}},
		universal: []*ConsumerEntry{universal},
	}
	key := utils.EventKey(0, utils.TopicHash(topic), 1)
	tag := string(key)
	var owners []string
	for owner := range view.localOwners(key) {
		owners = append(owners, owner.ID)
	}
	s.Require().Equal([]string{"universal", "first", "other"}, owners)
	d.hub.groupInFlight[groupDeliveryKey{topic: topic, group: "group", key: tag}] = second.ID
	d.hub.deliveryRecords[universal.ID] = map[string]deliveryRecord{tag: {}}
	owned, ready := d.hub.hasReadyOwner(view, key)
	s.Require().True(owned && ready, "the other group can still receive the key")
	d.hub.groupInFlight[groupDeliveryKey{topic: topic, group: "other-group", key: tag}] = other.ID
	owned, ready = d.hub.hasReadyOwner(view, key)
	s.Require().True(owned)
	s.Require().False(ready)
	delete(d.hub.deliveryRecords[universal.ID], tag)
	owned, ready = d.hub.hasReadyOwner(view, key)
	s.Require().True(owned && ready, "universal delivery is independent of named groups")
}

func (s *ShardScanSuite) TestRepairRevisitsOlderInsertWhileTailKeepsGrowing() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.Register("local", "orders", "workers", make(chan *pb.QueueMessage, 1))
	d.Limits.Candidates, d.Limits.Examined, d.Limits.WorkTime = 1, 1, time.Hour
	due := time.Now().Add(-time.Second).UnixMilli()
	for id := uint64(1); id <= 4; id++ {
		putPipelineEvent(&s.Suite, d, "orders", id, due)
	}
	s.Require().Len(d.collectTopic("orders", time.Now().UnixMilli()).items, 1)
	older := putPipelineEvent(&s.Suite, d, "orders", 0, due-1000)
	foundOlder, foundTail := false, false
	tail := putPipelineEvent(&s.Suite, d, "orders", 5, due)
	for step := 0; step < 30; step++ {
		// The same due bucket is deliberate: freezing just the clock cutoff is insufficient.
		putPipelineEvent(&s.Suite, d, "orders", uint64(6+step), due)
		for _, item := range d.collectTopic("orders", time.Now().UnixMilli()).items {
			foundOlder = foundOlder || bytes.Equal(older, item.Key)
			foundTail = foundTail || bytes.Equal(tail, item.Key)
		}
		if step == 4 {
			s.Require().True(foundOlder, "a growing tail must not postpone the next repair pass")
		}
	}
	s.Require().True(foundTail, "newer keys must also make progress across repair passes")
}

func (s *ShardScanSuite) TestDiscoveryUsesLivePreloadKeysAndBoundedAssignedBatch() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.Register("local", "orders", "workers", make(chan *pb.QueueMessage, 8))
	d.Limits.WorkTime = time.Hour
	due := time.Now().Add(-time.Second).UnixMilli()
	keys := make([][]byte, 3)
	p := &topicPreload{epoch: d.hub.InterestView("orders").Epoch}
	for i := range keys {
		keys[i] = putPipelineEvent(&s.Suite, d, "orders", uint64(i+1), due)
		p.addKey([utils.EventKeySize]byte(keys[i]))
	}
	d.db = scanStartupDB{DB: d.db, beforeFirst: func() { p.removeKey([utils.EventKeySize]byte(keys[0])); p.removeKey([utils.EventKeySize]byte(keys[2])) }}
	// Exercise concurrent index updates as discovery reads it, without sharing heaps.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				p.addKey([utils.EventKeySize]byte{99})
				p.removeKey([utils.EventKeySize]byte{99})
			}
		}
	})
	result := d.discover(discoveryJob{topic: "orders", owner: p, dueSlots: 3, assigned: map[[utils.EventKeySize]byte]bool{[utils.EventKeySize]byte(keys[2]): true}})
	close(stop)
	wg.Wait()
	s.Require().Len(result.chunk.items, 1)
	s.Require().Equal(keys[0], result.chunk.items[0].Key, "removed preload entries must become discoverable while cached and assigned keys stay excluded")
}

func (s *ShardScanSuite) TestCyclicCursorBoundsFilteredWorkAndRevisitsOlderKeys() {
	d, _ := newPipelineTest(&s.Suite)
	d.Limits.Candidates, d.Limits.Examined, d.Limits.WorkTime = 2, 3, time.Hour
	ch := make(chan *pb.QueueMessage, 20)
	d.hub.Register("local", "orders", "workers", ch)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local"}, {ID: "remote"}}
	})
	due := time.Now().Add(-time.Second).UnixMilli()
	for id := uint64(1); id <= 10; id++ {
		putPipelineEvent(&s.Suite, d, "orders", id, due)
	}
	for i := 0; i < 12; i++ {
		s.Require().LessOrEqual(d.dispatchAll(), 2)
	}
	s.Require().Len(ch, 5)
	for id := uint64(1); id <= 10; id += 2 {
		state, err := raft.ReadDeliveryState(d.db, utils.EventKey(utils.CalculateBucket(due, d.TimeBucket), utils.TopicHash("orders"), id))
		s.Require().NoError(err)
		s.Require().Nil(state, "remote-only keys must not prepare")
	}
	older := putPipelineEvent(&s.Suite, d, "orders", 12, due-1000)
	for i := 0; i < 12 && len(ch) < 6; i++ {
		d.dispatchAll()
	}
	s.Require().Len(ch, 6)
	var found bool
	for len(ch) > 0 {
		if string((<-ch).DeliveryTag) == string(older) {
			found = true
		}
	}
	s.Require().True(found, "insertions behind a cursor must be revisited")
}

func (s *ShardScanSuite) TestExactDueTimeInCoarseBucketAndMaintenanceWithoutConsumers() {
	d, ledger := newPipelineTest(&s.Suite)
	d.TimeBucket = 10 * time.Second
	ch := make(chan *pb.QueueMessage, 1)
	d.hub.Register("universal", "orders", "", ch)
	now := time.Now().UnixMilli()
	key := putPipelineEvent(&s.Suite, d, "orders", 1, now+10000) //nolint
	s.Require().Empty(d.collectTopic("orders", now+20000).items, "a coarse range upper bound cannot authorize an early delivery")
	// Prepare a separate already due universal-only interest, then disconnect
	// the last local subscriber. Maintenance must still release its receipt.
	key = putPipelineEvent(&s.Suite, d, "orders", 2, now-1000)
	state, err := ledger.Prepare("orders", key)
	s.Require().NoError(err)
	s.Require().True(state.Needs("u:universal"))
	d.hub.Unregister("universal")
	chunk := d.collectMaintenance()
	s.Require().Len(chunk.items, 1)
	_, err = d.prepareChunk(context.Background(), chunk)
	s.Require().NoError(err)
	_, _, err = d.db.Get(key)
	s.Require().ErrorIs(err, storage.ErrNotFound)
}

type scanStartupDB struct {
	storage.DB
	beforeNewIter func()
	beforeFirst   func()
}

func (db scanStartupDB) NewIter(opts *storage.IterOptions) (storage.Iterator, error) {
	if db.beforeNewIter != nil {
		db.beforeNewIter()
	}
	iter, err := db.DB.NewIter(opts)
	if err != nil {
		return nil, err
	}
	return scanStartupIterator{Iterator: iter, beforeFirst: db.beforeFirst}, nil
}

type scanStartupIterator struct {
	storage.Iterator
	beforeFirst func()
}

func (iter scanStartupIterator) First() bool {
	if iter.beforeFirst != nil {
		iter.beforeFirst()
	}
	return iter.Iterator.First()
}

func newScanProgressTest(s *suite.Suite, maintenance bool) (*Dispatcher, [][]byte, func() deliveryChunk, string) {
	s.T().Helper()
	d, ledger := newPipelineTest(s)
	d.hub.Register("local", "orders", "", make(chan *pb.QueueMessage, 3))
	var keys [][]byte
	for id := uint64(1); id <= 3; id++ {
		key := putPipelineEvent(s, d, "orders", id, time.Now().Add(-time.Second).UnixMilli())
		keys = append(keys, key)
		if maintenance {
			_, err := ledger.Prepare("orders", key)
			s.Require().NoError(err)
		}
	}
	if maintenance {
		d.hub.Unregister("local") // Make the prepared receipts stale.
		return d, keys, d.collectMaintenance, maintenanceTopic
	}
	return d, keys, func() deliveryChunk { return d.collectTopic("orders", time.Now().UnixMilli()) }, "orders"
}

func (s *ShardScanSuite) TestScanProgressWhenStartupExceedsBudget() {
	for _, maintenance := range []bool{false, true} {
		name := "delivery"
		if maintenance {
			name = "maintenance"
		}
		s.Run(name, func() {
			for _, stage := range []string{"NewIter", "First"} {
				s.Run(stage, func() {
					d, keys, collect, cursor := newScanProgressTest(&s.Suite, maintenance)
					d.Limits.WorkTime = time.Millisecond
					db := scanStartupDB{DB: d.db}
					delay := func() { time.Sleep(2 * d.Limits.WorkTime) }
					if stage == "NewIter" {
						db.beforeNewIter = delay
					} else {
						db.beforeFirst = delay
					}
					d.db = db
					for i, key := range keys {
						chunk := collect()
						s.Require().Len(chunk.items, 1, "make progress, then yield on the exhausted time budget")
						s.Require().Equal(key, chunk.items[0].Key, "successive scans must visit successive keys")
						if i < len(keys)-1 {
							s.Require().NotEmpty(d.cursors[cursor].after)
						}
					}
					s.Require().Empty(d.cursors[cursor].after, "reaching the end resets the cyclic cursor")
					s.Require().Equal(keys[0], collect().items[0].Key, "a completed pass must revisit earlier keys")
				})
			}
		})
	}
}

func (s *ShardScanSuite) TestScanProgressDoesNotBypassRevokedPermit() {
	for _, maintenance := range []bool{false, true} {
		name := "delivery"
		if maintenance {
			name = "maintenance"
		}
		s.Run(name, func() {
			d, _, collect, cursor := newScanProgressTest(&s.Suite, maintenance)
			epoch, _ := d.hub.DeliveryEpoch()
			d.hub.SetDeliveryFence(func() (uint64, bool) { return epoch, true }, time.Second)
			d.hub.GrantDeliveryPermit(epoch, time.Now())
			d.Limits.WorkTime = time.Nanosecond
			d.db = scanStartupDB{DB: d.db, beforeFirst: func() {
				d.hub.WithRebalanceBarrier(func() {})
			}}
			s.Require().Empty(collect().items)
			s.Require().Empty(d.cursors[cursor].after, "revocation during startup must stop even the first key")
		})
	}
}

func (s *ShardScanSuite) TestShardDiscoveryReservesDueLaneBeforePreload() {
	d, _ := newPipelineTest(&s.Suite)
	owner := &topicPreload{shardScans: make([]shardScanState, 64)}
	for i := range 62 {
		owner.shardScans[i].cursor.shards = &shardedDueScan{idleUntil: noDueBucket, idleRev: 1}
	}
	job := discoveryJob{owner: owner, revision: 1, tracksRevision: true, dueSlots: 1, futureSlots: 1}
	for _, lane := range []int{62, 63, 62, 63} {
		jobs := d.shardDiscoveryJobs(job, time.Now())
		s.Require().Len(jobs, 1)
		s.Require().Equal(lane, jobs[0].shardLane)
		s.Require().Equal(1, jobs[0].dueSlots)
	}
}

func newShardBudgetTest(s *suite.Suite, layout, workers int) (*Dispatcher, discoveryJob) {
	s.T().Helper()
	d, _ := newPipelineTest(s)
	d.Limits.Bytes, d.Limits.WorkTime = 256<<10, time.Second
	d.PreloadLookahead = time.Minute
	d.hub.SetLocalReplica(1)
	d.hub.SetGroupMembership(func(string, string) []metadata.ConsumerMember {
		return []metadata.ConsumerMember{{ID: "local", NodeID: 1}}
	})
	const topic = "orders"
	d.hub.Register("local", topic, "group", make(chan *pb.QueueMessage, 1))
	view := d.hub.InterestView(topic)
	owner := &topicPreload{epoch: view.Epoch, assignmentEpoch: view.assignmentEpoch, shardScans: splitShardScans(view, workers, layout)}
	return d, discoveryJob{
		topic: topic, owner: owner, dueSlots: d.Limits.Candidates,
		cursor: scanCursor{epoch: view.Epoch, assignmentEpoch: view.assignmentEpoch},
	}
}

func putShardBudgetPayload(s *suite.Suite, d *Dispatcher, topic string, slot, id, size int, at time.Time) []byte {
	s.T().Helper()
	value, err := proto.Marshal(&storagepb.StoredMessage{
		Topic: topic, Payload: bytes.Repeat([]byte("x"), size), EnqueuedAtUnixMs: at.UnixMilli(),
	})
	s.Require().NoError(err)
	bucket := utils.ShardStorageBucket(slot, utils.CalculateBucket(at.UnixMilli(), d.TimeBucket))
	key := bucket.EventKey(utils.TopicHash(topic), uint64(id))
	s.Require().NoError(storeProbeEvent(d.db, key, value))
	return key
}

func runShardBudgetPass(d *Dispatcher, base discoveryJob) []discoveryResult {
	jobs := d.shardDiscoveryJobs(base, time.Now())
	results := make(chan discoveryResult, len(jobs))
	d.runDiscoveryPass(context.Background(), jobs, results)
	pass := make([]discoveryResult, 0, len(jobs))
	for range jobs {
		pass = append(pass, <-results)
	}
	return pass
}

func (s *ShardScanSuite) TestShardDiscoverySharesPayloadBudgetAcrossLanes() {
	for _, workers := range []int{1, 64} {
		s.Run(fmt.Sprintf("%d_workers", workers), func() {
			d, base := newShardBudgetTest(&s.Suite, 64, workers)
			due := time.Now().Add(-time.Second)
			for slot := 64; slot < 128; slot++ {
				putShardBudgetPayload(&s.Suite, d, base.topic, slot, slot, 96<<10, due)
			}
			results := runShardBudgetPass(d, base)
			s.Require().Len(results, workers)
			retained := 0
			for _, result := range results {
				for _, payload := range result.chunk.payloads {
					retained += len(payload.message.Payload)
				}
			}
			s.Require().Equal(192<<10, retained, "the pass can afford exactly two payloads")
		})
	}
}

func (s *ShardScanSuite) TestShardDiscoveryRetriesOversizedPayloadOnRotatingLead() {
	d, base := newShardBudgetTest(&s.Suite, 2, 2)
	due := time.Now().Add(-time.Second)
	first := putShardBudgetPayload(&s.Suite, d, base.topic, 2, 1, 320<<10, due)
	second := putShardBudgetPayload(&s.Suite, d, base.topic, 3, 2, 320<<10, due)
	for _, want := range [][]byte{first, second} {
		var admitted [][]byte
		for _, result := range runShardBudgetPass(d, base) {
			base.owner.shardScans[result.job.shardLane].cursor = result.cursor
			for _, item := range result.chunk.items {
				admitted = append(admitted, item.Key)
				base.owner.addKey([utils.EventKeySize]byte(item.Key))
			}
		}
		s.Require().Equal([][]byte{want}, admitted)
	}
}

func (s *ShardScanSuite) TestShardDiscoveryPreloadSharesPayloadBudgetAndRetriesDeferredKey() {
	d, base := newShardBudgetTest(&s.Suite, 2, 1)
	now := time.Now()
	putShardBudgetPayload(&s.Suite, d, base.topic, 2, 1, 96<<10, now.Add(-time.Second))
	putShardBudgetPayload(&s.Suite, d, base.topic, 2, 2, 96<<10, now.Add(-time.Second))
	future := putShardBudgetPayload(&s.Suite, d, base.topic, 2, 3, 96<<10, now.Add(30*time.Second))
	base.futureSlots = 1
	results := runShardBudgetPass(d, base)
	s.Require().Len(results, 1)
	s.Require().Len(results[0].chunk.items, 2)
	s.Require().Empty(results[0].future)
	s.Require().Equal(future, results[0].after)
	s.Require().False(results[0].futureExhausted)
	base.owner.shardScans[0].futureAfter = results[0].after
	base.dueSlots = 0
	results = runShardBudgetPass(d, base)
	s.Require().Len(results, 1)
	s.Require().Len(results[0].future, 1)
	s.Require().Equal([utils.EventKeySize]byte(future), results[0].future[0].key)
}

func (s *ShardScanSuite) TestShardDiscoveryAtMaxLayoutFindsSparseDueAndFutureKeys() {
	d, base := newShardBudgetTest(&s.Suite, utils.MaxVirtualShards, 2)
	d.Limits.Examined = 32
	base.futureSlots = 2
	now := time.Now()
	const firstSlot = utils.MaxVirtualShards
	const lastSlot = 2*utils.MaxVirtualShards - 1
	due := putShardBudgetPayload(&s.Suite, d, base.topic, firstSlot+1024, 1, 32, now.Add(-time.Second))
	future := putShardBudgetPayload(&s.Suite, d, base.topic, lastSlot, 2, 32, now.Add(30*time.Second))
	byLane := make(map[int]discoveryResult)
	for _, result := range runShardBudgetPass(d, base) {
		byLane[result.job.shardLane] = result
	}
	s.Require().Len(byLane, 2)
	s.Require().Len(byLane[0].chunk.items, 1)
	s.Require().Equal(due, byLane[0].chunk.items[0].Key)
	s.Require().Empty(byLane[1].chunk.items)
	s.Require().Len(byLane[1].future, 1)
	s.Require().Equal([utils.EventKeySize]byte(future), byLane[1].future[0].key)
}

func (s *ShardScanSuite) TestShardDiscoveryResumesSparseSeekWithOneKeyBudget() {
	for _, tracked := range []bool{false, true} {
		s.Run(fmt.Sprintf("tracked=%t", tracked), func() {
			d, base := newShardBudgetTest(&s.Suite, utils.MaxVirtualShards, 1)
			d.Limits.Examined = 1
			due := putShardBudgetPayload(&s.Suite, d, base.topic, 2*utils.MaxVirtualShards-1, 1, 32, time.Now().Add(-time.Second))
			if tracked {
				watch := watchTopic(d.db, utils.TopicHash(base.topic))
				defer watch.Close()
				base.shardRevisions = new(storage.TopicRevisionSnapshot)
				base.revision = watch.Read(base.shardRevisions)
				base.tracksRevision = true
			}
			for range 6 {
				results := runShardBudgetPass(d, base)
				s.Require().Len(results, 1)
				result := results[0]
				base.owner.shardScans[0].cursor = result.cursor
				if len(result.chunk.items) != 0 {
					s.Require().Len(result.chunk.items, 1)
					s.Require().Equal(due, result.chunk.items[0].Key)
					return
				}
			}
			s.Require().FailNow("discovery did not reach the last shard within six passes")
		})
	}
}

func (s *ShardScanSuite) TestSingleShardLayoutDiscoversDueAndFutureKeys() {
	d, base := newShardBudgetTest(&s.Suite, 1, 1)
	d.PreloadMaxMessages = 2
	now := time.Now()
	due := putShardBudgetPayload(&s.Suite, d, base.topic, 1, 1, 32, now.Add(-time.Second))
	future := putShardBudgetPayload(&s.Suite, d, base.topic, 1, 2, 32, now.Add(30*time.Second))

	chunk := d.collectTopic(base.topic, now.UnixMilli())
	s.Require().Len(chunk.items, 1)
	s.Require().Equal(due, chunk.items[0].Key)

	preload := &topicPreload{}
	s.Require().True(d.preloadTopic(base.topic, preload, d.hub.InterestView(base.topic), now.UnixMilli()))
	s.Require().Len(preload.items, 1)
	s.Require().Equal([utils.EventKeySize]byte(future), preload.items[0].key)
}

func (s *ShardScanSuite) TestShardDiscoveryResumesSeekWhileCurrentShardReceivesWrites() {
	d, base := newShardBudgetTest(&s.Suite, utils.MaxVirtualShards, 1)
	d.Limits.Examined = 1
	watch := watchTopic(d.db, utils.TopicHash(base.topic))
	defer watch.Close()
	base.shardRevisions = new(storage.TopicRevisionSnapshot)
	base.tracksRevision = true

	now := time.Now()
	const writingSlot = utils.MaxVirtualShards
	const lastSlot = 2*utils.MaxVirtualShards - 1
	due := putShardBudgetPayload(&s.Suite, d, base.topic, lastSlot, 1, 32, now.Add(-time.Second))
	for pass := range 6 {
		putShardBudgetPayload(&s.Suite, d, base.topic, writingSlot, pass+2, 32, now.Add(time.Hour))
		base.revision = watch.Read(base.shardRevisions)

		results := runShardBudgetPass(d, base)
		s.Require().Len(results, 1)
		result := results[0]
		base.owner.shardScans[0].cursor = result.cursor
		if len(result.chunk.items) != 0 {
			s.Require().Len(result.chunk.items, 1)
			s.Require().Equal(due, result.chunk.items[0].Key)
			return
		}
	}
	s.Require().FailNow("discovery did not reach the last shard while the first shard received writes")
}
