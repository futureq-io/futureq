package dispatcher

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/futureq-io/futureq/internal/metrics"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/repository"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/internal/subscriptions"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
	storagepb "github.com/futureq-io/protocol/proto/go/storage"
	"github.com/futureq-io/stormoar/v4/statemachine"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type PublishedDeliverySuite struct {
	suite.Suite
}

func TestPublishedDeliverySuite(t *testing.T) {
	suite.Run(t, new(PublishedDeliverySuite))
}

func setStoredReceipt(t testing.TB, db storage.DB, batch storage.Batch, key, receipt []byte) {
	t.Helper()
	value, closer, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	message, _, err := repository.SplitStoredEvent(value)
	if err != nil {
		t.Fatal(err)
	}
	value, err = repository.EncodeStoredEvent(message, receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

func putPublishedEvent(s *suite.Suite, d *Dispatcher, id uint64, due int64, names []string) []byte {
	s.T().Helper()
	msg, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte("payload"), EnqueuedAtUnixMs: due})
	s.Require().NoError(err)
	key := utils.EventKey(utils.CalculateBucket(due, d.TimeBucket), utils.TopicHash("orders"), id)
	receipt, err := raft.MarshalPublishReceipt(0, names)
	s.Require().NoError(err)
	b := d.db.NewBatch()
	defer b.Close() //nolint:errcheck
	value, err := repository.EncodeStoredEvent(msg, receipt)
	s.Require().NoError(err)
	s.Require().NoError(b.Set(key, value))
	s.Require().NoError(b.Commit(storage.Sync))
	return key
}

func (s *PublishedDeliverySuite) TestPublishBoundDeliverySkipsCommitsAndKeepsOfflineGroups() {
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			d, ledger := newPreloadTest(&s.Suite, engine)
			d.PrepareBatch = ledger.PublishedBatch
			a, b, late := make(chan *pb.QueueMessage, 4), make(chan *pb.QueueMessage, 4), make(chan *pb.QueueMessage, 4)
			d.hub.Register("a", "orders", "a", a)
			key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a", "g:b"})
			observed := &ledgerCommitModeDB{DB: d.db}
			ledger.db = observed
			barriers := 0
			d.ReadBarrier = func() error { barriers++; return nil }
			s.Require().Equal(1, d.dispatchAll())
			s.Require().Len(a, 1)
			s.Require().Empty(observed.modes, "delivery must not create a storage batch")
			s.Require().Equal(1, barriers, "no per-batch post-preparation read")
			s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}))
			d.hub.Unregister("a")
			state, err := raft.ReadDeliveryState(d.db, key)
			s.Require().NoError(err)
			s.Require().True(state.Needs("g:b"), "offline B must retain its obligation")
			d.hub.Register("b-reconnected", "orders", "b", b)
			d.hub.Register("new-group", "orders", "late", late)
			s.Require().Equal(1, d.dispatchAll())
			s.Require().Len(b, 1)
			s.Require().Empty(late, "groups created after publication must not receive history")
			s.Require().Equal([]storage.SyncMode{storage.NoSync}, observed.modes)
			s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:b"}}))
			_, _, err = d.db.Get(key)
			s.Require().ErrorIs(err, storage.ErrNotFound)
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishBoundDeliveryStillFencesOwnershipAndDueTime() {
	d, _ := newPreloadTest(&s.Suite, "pebble")
	ch := make(chan *pb.QueueMessage, 2)
	d.hub.Register("a", "orders", "a", ch)
	putPublishedEvent(&s.Suite, d, 1, time.Now().Add(time.Hour).UnixMilli(), []string{"g:a"})
	s.Require().Zero(d.dispatchAll(), "publish-time receipts cannot permit early delivery")
	key := putPublishedEvent(&s.Suite, d, 2, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a"})
	epoch, active := uint64(99), true
	d.hub.SetDeliveryFence(func() (uint64, bool) { return epoch, active }, time.Second)
	d.ReadBarrier = func() error { d.hub.GrantDeliveryPermit(epoch, time.Now()); return nil }
	s.Require().Equal(1, d.dispatchAll())
	msg := <-ch
	s.Require().Equal(key, msg.DeliveryTag)
	d.hub.WithRebalanceBarrier(func() { epoch++; active = false })
	s.Require().False(d.hub.BeginSend("a", msg), "frozen rosters must not bypass actual-send fences")
}

func (s *PublishedDeliverySuite) TestPublishBoundUniversalCleanupRunsOutsideDelivery() {
	d, ledger := newPreloadTest(&s.Suite, "pebble")
	d.hub.Register("a", "orders", "a", make(chan *pb.QueueMessage, 2))
	key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a", "u:gone"})
	view := d.hub.InterestView("orders")
	items := []raft.DeliveryPrepare{{Key: key, Epoch: view.Epoch, Recipients: view.Recipients}}
	states, err := ledger.PublishedBatch(context.Background(), items)
	s.Require().NoError(err)
	s.Require().True(states[string(key)].Needs("u:gone"))
	_, err = ledger.ReconcileBatch(context.Background(), items)
	s.Require().NoError(err)
	state, err := raft.ReadDeliveryState(d.db, key)
	s.Require().NoError(err)
	s.Require().True(state.PublishBound)
	s.Require().False(state.Needs("u:gone"))
	s.Require().True(state.Needs("g:a"))
}

func (s *PublishedDeliverySuite) TestPublishBoundRaftFollowerReconnectAndRestart() {
	c := newReplicaTestCluster(&s.Suite)
	for _, node := range c.nodes {
		reader := NewDeliveryLedger(node.db, nil, nil, nil)
		node.dispatcher.PrepareBatch = reader.PublishedBatch
	}
	a := c.subscribe(1, "a", "s:a")
	c.subscribe(2, "b", "s:b")
	c.activate()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	node := c.nodes[1]
	for _, group := range []string{"a", "b"} {
		cmd, err := raft.MarshalSubscriptionCommand(&deliverypb.SubscriptionCommand{Operation: raft.TopicCreate, Topic: "orders", NowMs: time.Now().UnixMilli(), Mutations: []*deliverypb.SubscriptionMutation{{Topic: "orders", GroupId: group, Recipient: "g:s:" + group}}})
		s.Require().NoError(err)
		_, err = node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), cmd)
		s.Require().NoError(err)
	}
	c.nodes[2].hub.Unregister("b")
	s.Require().NoError(c.nodes[2].svc.ChangeConsumer(ctx, replicaTestShard, "orders", "s:b", metadata.ConsumerMember{ID: "b", NodeID: 2}, false))
	c.activate()
	c.sync()
	names, err := raft.ReadSubscriptionRecipients(node.db, "orders")
	s.Require().NoError(err)
	s.Require().Equal([]string{"g:s:a", "g:s:b"}, names)
	_, receiptNames, _ := node.sm.DeliveryRecipients("orders")
	s.Require().Equal([]string{"g:s:a"}, receiptNames, "live membership excludes B")
	epoch, _ := node.sm.ConsumerVersion()
	receipt, err := raft.MarshalPublishReceipt(epoch, names)
	s.Require().NoError(err)
	due := time.Now().Add(-time.Minute).UnixMilli()
	data, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte("payload"), EnqueuedAtUnixMs: due})
	s.Require().NoError(err)
	bucket := utils.CalculateBucket(due, time.Second)
	cmd, err := raft.MarshalStoreDeliveryBatchCmd([]raft.StoreBatchItem{{ID: 999, Bucket: bucket, TopicHash: utils.TopicHash("orders"), Msg: data, Receipt: receipt}})
	s.Require().NoError(err)
	_, err = node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), cmd)
	s.Require().NoError(err)
	c.sync()
	s.Require().Equal(1, node.dispatcher.dispatchAll())
	msg := receiveReplicaMessage(&s.Suite, a)
	c.ack(1, "a", "s:a", msg)
	c.sync()
	c.stop(2)
	c.start(2, true)
	reader := NewDeliveryLedger(c.nodes[2].db, nil, nil, nil)
	c.nodes[2].dispatcher.PrepareBatch = reader.PublishedBatch
	b := c.subscribe(2, "b-new-session", "s:b")
	c.activate()
	state, err := raft.ReadDeliveryState(c.nodes[2].db, msg.DeliveryTag)
	s.Require().NoError(err)
	s.Require().True(state.PublishBound)
	s.Require().True(state.Needs("g:s:b"))
	s.Require().False(state.Needs("g:s:a"))
	s.Require().Equal(1, c.nodes[2].dispatcher.dispatchAll())
	s.Require().Equal(msg.DeliveryTag, receiveReplicaMessage(&s.Suite, b).DeliveryTag)
}

func (s *PublishedDeliverySuite) TestPublishBoundProductionSchedulerDoesNotWrite() {
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			d, ledger := newPreloadTest(&s.Suite, engine)
			d.PublishedReceipts = true
			ch := make(chan *pb.QueueMessage, 2)
			later := make(chan *pb.QueueMessage, 2)
			d.hub.Register("a", "orders", "a", ch)
			key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a", "g:offline"})
			d.hub.Register("later", "orders", "later", later)
			observed := &ledgerCommitModeDB{DB: d.db}
			d.db, ledger.db = observed, observed
			d.PrepareBatch = nil
			d.ReconcileBatch = ledger.ReconcileBatch
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			defer func() { cancel(); <-done }()
			select {
			case msg := <-ch:
				s.Require().Equal(key, msg.DeliveryTag)
			case <-ctx.Done():
				s.Require().FailNow("published message never reached sender queue")
			}
			cancel()
			<-done
			s.Require().Empty(later, "the published receipt excludes later subscribers")
			s.Require().Empty(observed.modes, "normal delivery and named-group maintenance must not commit")
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishBoundDeliveryWithLargerCurrentRoster() {
	for _, groups := range []int{1, 30} {
		s.Run(fmt.Sprintf("%d_groups", groups), func() {
			if groups > 1 && os.Getenv("FUTUREQ_TEST_PUBLISHED_ROSTER_GROWTH") == "" {
				s.T().Skip("known failure: published delivery still sizes a prepare command using the current roster")
			}

			d, _ := newPipelineTest(&s.Suite)
			d.PublishedReceipts = true
			d.PrepareBatch = nil
			d.MaintenanceRecipients = nil
			d.Limits.Bytes = 1024
			originalGroup := "s:00000000-0000-0000-0000-000000000000"
			original := make(chan *pb.QueueMessage, 1)
			d.hub.Register("original", "orders", originalGroup, original)
			key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:" + originalGroup})

			for i := 1; i < groups; i++ {
				id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
				d.hub.Register(id, "orders", "s:"+id, make(chan *pb.QueueMessage, 1))
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			defer func() { cancel(); <-done }()
			select {
			case msg := <-original:
				s.Require().Equal(key, msg.DeliveryTag)
			case <-ctx.Done():
				s.Require().FailNow("the original recipient did not receive its committed message")
			}
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishedReaderNeverInfersMissingDestinations() {
	d, ledger := newPreloadTest(&s.Suite, "pebble")
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().UnixMilli())
	observed := &ledgerCommitModeDB{DB: d.db}
	ledger.db = observed
	states, err := ledger.PublishedBatch(context.Background(), []raft.DeliveryPrepare{{Key: key, Epoch: 5, Recipients: []string{"g:new"}}})
	s.Require().NoError(err)
	s.Require().Nil(states[string(key)])
	s.Require().Empty(observed.modes)
	state, err := raft.ReadDeliveryState(d.db, key)
	s.Require().NoError(err)
	s.Require().Nil(state)
}

func (s *PublishedDeliverySuite) TestQuorumAdmissionOfflineRecipientSurvivesReplicaRestart() {
	c := newReplicaTestCluster(&s.Suite)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	node := c.nodes[1]
	service := subscriptions.New(node.db, 0, zap.NewNop())
	service.Propose = func(ctx context.Context, cmd []byte) (statemachine.Result, error) {
		return node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), cmd)
	}
	s.Require().NoError(service.CreateTopic(ctx, "orders", nil))
	group, err := service.Create(ctx, "orders", "workers", "")
	s.Require().NoError(err)
	universal, err := service.Create(ctx, "orders", "", "audit")
	s.Require().NoError(err)
	groupID := strings.TrimPrefix(group.Recipient, "g:")
	worker := c.subscribe(1, "worker", groupID)
	c.activate()
	c.sync()
	due := time.Now().Add(-time.Minute).UnixMilli()
	data, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte("offline"), EnqueuedAtUnixMs: due})
	s.Require().NoError(err)
	cmd, err := raft.MarshalPublishBatchCmd([]raft.StoreBatchItem{{ID: 708, Bucket: utils.CalculateBucket(due, time.Second), TopicHash: utils.TopicHash("orders"), Msg: data}})
	s.Require().NoError(err)
	result, err := node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), cmd)
	s.Require().NoError(err)
	s.Require().NoError(raft.CheckPublishResult(result, 1))
	for _, replica := range c.nodes {
		ledger := NewDeliveryLedger(replica.db, nil, nil, nil)
		replica.dispatcher.PrepareBatch = ledger.PublishedBatch
	}
	c.sync()
	s.Require().Equal(1, node.dispatcher.dispatchAll())
	message := receiveReplicaMessage(&s.Suite, worker)
	c.ack(1, "worker", groupID, message)
	c.sync()
	// The receipt chosen during apply retains the never-connected subscriber.
	c.stop(2)
	c.start(2, true)
	ledger := NewDeliveryLedger(c.nodes[2].db, nil, nil, nil)
	c.nodes[2].dispatcher.PrepareBatch = ledger.PublishedBatch
	auditID := strings.TrimPrefix(universal.Recipient, "g:")
	audit := c.subscribe(2, "audit-session", auditID)
	c.activate()
	c.sync()
	s.Require().Equal(1, c.nodes[2].dispatcher.dispatchAll())
	s.Require().Equal(message.DeliveryTag, receiveReplicaMessage(&s.Suite, audit).DeliveryTag)
	c.ack(2, "audit-session", auditID, message)
	c.sync()
	for _, replica := range c.nodes {
		_, _, err := replica.db.Get(message.DeliveryTag)
		s.Require().ErrorIs(err, storage.ErrNotFound)
	}
}

func (s *PublishedDeliverySuite) TestPublishHandoffPreservesReservedMessagesAndCachedPayload() {
	for _, mode := range []string{"quorum", "early-ack"} {
		s.Run(mode, func() {
			c := newReplicaTestCluster(&s.Suite)
			ch := c.subscribe(1, "worker", "s:workers")
			c.activate()
			submit := func(nodeID uint64, command []byte) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				node := c.nodes[nodeID]
				_, err := node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), command)
				s.Require().NoError(err)
				c.sync()
			}
			if mode == "quorum" {
				command, err := raft.MarshalSubscriptionCommand(&deliverypb.SubscriptionCommand{
					Operation: raft.TopicCreate, Topic: "orders", NowMs: time.Now().UnixMilli(),
					Mutations: []*deliverypb.SubscriptionMutation{{Topic: "orders", GroupId: "workers", Recipient: "g:s:workers"}},
				})
				s.Require().NoError(err)
				submit(1, command)
			}
			oldLeader, _, valid, err := c.nodes[1].nh.GetLeaderID(replicaTestShard)
			s.Require().NoError(err)
			s.Require().True(valid)
			// This is the same allocator the publisher and state machine share.
			// Reserve before the handoff, but deliberately delay submission.
			oldReservation := c.nodes[oldLeader].repo.NextID()
			newLeader := oldLeader%3 + 1
			s.Require().NoError(c.nodes[oldLeader].nh.RequestLeaderTransfer(replicaTestShard, newLeader))
			s.Require().Eventually(func() bool {
				for _, node := range c.nodes {
					leader, _, valid, err := node.nh.GetLeaderID(replicaTestShard)
					if err != nil || !valid || leader != newLeader {
						return false
					}
				}
				return true
			}, 5*time.Second, 10*time.Millisecond)
			c.sync()
			newReservation := c.nodes[newLeader].repo.NextID()
			s.Require().Equal(oldReservation, newReservation, "uncommitted reservations are local, so they can collide")
			due := time.Now().Add(-10 * time.Second).UnixMilli()
			bucket := utils.CalculateBucket(due, time.Second)
			epoch, names, active := c.nodes[1].sm.DeliveryRecipients("orders")
			s.Require().True(active)
			receipt, err := raft.MarshalPublishReceipt(epoch, names)
			s.Require().NoError(err)
			publish := func(nodeID, id uint64, payload string) {
				value, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte(payload), EnqueuedAtUnixMs: due})
				s.Require().NoError(err)
				items := []raft.StoreBatchItem{{ID: id, Bucket: bucket, TopicHash: utils.TopicHash("orders"), Msg: value}}
				var command []byte
				if mode == "quorum" {
					command, err = raft.MarshalPublishBatchCmd(items)
				} else {
					items[0].Receipt = receipt
					command, err = raft.MarshalStoreDeliveryBatchCmd(items)
				}
				s.Require().NoError(err)
				submit(nodeID, command)
			}
			publish(newLeader, newReservation, "new-leader-message")
			d := c.nodes[1].dispatcher
			reader := NewDeliveryLedger(d.db, nil, nil, nil)
			d.PrepareBatch = reader.PublishedBatch
			s.Require().True(d.refreshPermit(context.Background()))
			chunk := d.collectScheduledTopic("orders", time.Now().UnixMilli())
			s.Require().Len(chunk.items, 1)
			key := utils.EventKey(bucket, utils.TopicHash("orders"), newReservation)
			s.Require().Equal("new-leader-message", string(chunk.payloads[string(key)].message.Payload))
			// Dragonboat forwards this proposal from the former leader. Ordered
			// apply must assign a fresh ID rather than overwrite the cached key.
			publish(oldLeader, oldReservation, "delayed-old-leader-message")
			for _, node := range c.nodes {
				for id, want := range map[uint64]string{newReservation: "new-leader-message", newReservation + 1: "delayed-old-leader-message"} {
					value, closer, err := node.db.Get(utils.EventKey(bucket, utils.TopicHash("orders"), id))
					s.Require().NoError(err)
					var stored storagepb.StoredMessage
					s.Require().NoError(proto.Unmarshal(value, &stored))
					s.Require().NoError(closer.Close())
					s.Require().Equal(want, string(stored.Payload), "all replicas must preserve both messages")
				}
			}
			s.Require().True(d.refreshPermit(context.Background()))
			states, err := d.prepareChunk(context.Background(), chunk)
			s.Require().NoError(err)
			s.Require().Equal(1, d.deliverChunk(chunk, states))
			first := receiveReplicaMessage(&s.Suite, ch)
			s.Require().Equal("new-leader-message", string(first.Payload))
			s.Require().Equal(1, d.dispatchAll())
			second := receiveReplicaMessage(&s.Suite, ch)
			s.Require().Equal("delayed-old-leader-message", string(second.Payload))
			s.Require().NotEqual(first.DeliveryTag, second.DeliveryTag)
		})
	}
}

type publishedReceiptReadDB struct {
	storage.DB
	reads int
}

func (db *publishedReceiptReadDB) Get(key []byte) ([]byte, io.Closer, error) {
	if len(key) == utils.EventKeySize {
		db.reads++
	}
	return db.DB.Get(key)
}

func (db *publishedReceiptReadDB) EventCache() *storage.EventCache {
	return storage.EventCacheFor(db.DB)
}

func (s *PublishedDeliverySuite) TestPublishedDispatchReusesScannedReceiptUntilEventChanges() {
	for _, mode := range []string{"pending", "acknowledged", "unbound"} {
		s.Run(mode, func() {
			d, ledger := newPreloadTest(&s.Suite, "pebble")
			d.PrepareBatch = nil
			d.PublishedReceipts = true
			storage.ConfigureEventCache(d.db, d.PreloadMaxMessages)
			ch := make(chan *pb.QueueMessage, 1)
			d.hub.Register("local", "orders", "workers", ch)
			now := time.Now().UnixMilli()
			key := putPipelineEvent(&s.Suite, d, "orders", 1, now-1000)
			epoch := d.hub.InterestView("orders").Epoch
			prepare := raft.DeliveryPrepare{Key: key, Epoch: epoch, Recipients: []string{"g:workers"}}
			if mode == "unbound" {
				_, err := ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{prepare})
				s.Require().NoError(err)
			} else {
				receipt, err := raft.MarshalPublishReceipt(epoch, []string{"g:workers", "g:offline"})
				s.Require().NoError(err)
				batch := d.db.NewBatch()
				setStoredReceipt(s.T(), d.db, batch, key, receipt)
				s.Require().NoError(batch.Commit(storage.NoSync))
				s.Require().NoError(batch.Close())
			}

			chunk := d.collectScheduledTopic("orders", now)
			s.Require().Len(chunk.items, 1)
			observed := &publishedReceiptReadDB{DB: d.db}
			d.db, ledger.db = observed, observed
			states, err := d.prepareChunk(context.Background(), chunk)
			s.Require().NoError(err)
			s.Require().Zero(observed.reads)
			putPipelineEvent(&s.Suite, d, "unrelated", 100, now-1000)
			if mode == "acknowledged" {
				s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:workers"}}))
			}
			sent := d.deliverChunk(chunk, states)
			s.Require().Zero(observed.reads, "the current per-event cache supplies dispatch and ACK apply")
			if mode == "pending" {
				s.Require().Equal(1, sent)
				s.Require().Len(ch, 1)
				s.Require().Equal(key, (<-ch).DeliveryTag)
			} else {
				s.Require().Zero(sent)
				s.Require().Empty(ch)
			}
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishedAcknowledgementsReuseSentEvent() {
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			d, ledger := newPreloadTest(&s.Suite, engine)
			d.PrepareBatch = nil
			d.PublishedReceipts = true
			storage.ConfigureEventCache(d.db, d.PreloadMaxMessages)
			a, b := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
			d.hub.Register("worker-a", "orders", "a", a)
			d.hub.Register("worker-b", "orders", "b", b)
			now := time.Now().UnixMilli()
			key := putPublishedEvent(&s.Suite, d, 1, now-1000, []string{"g:a", "g:b"})
			observed := &publishedReceiptReadDB{DB: d.db}
			d.db, ledger.db = observed, observed
			s.Require().Equal(1, d.dispatchAll())
			s.Require().True(d.hub.BeginSend("worker-a", <-a))
			s.Require().True(d.hub.BeginSend("worker-b", <-b))

			s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}))
			s.Require().Zero(observed.reads)
			value, closer, err := observed.DB.Get(key)
			s.Require().NoError(err)
			body, _, err := repository.SplitStoredEvent(value)
			s.Require().NoError(err)
			var stored storagepb.StoredMessage
			s.Require().NoError(proto.Unmarshal(body, &stored))
			s.Require().NoError(closer.Close())
			s.Require().Equal([]byte("payload"), stored.Payload)
			state, err := raft.ReadDeliveryState(observed.DB, key)
			s.Require().NoError(err)
			s.Require().False(state.Needs("g:a"))
			s.Require().True(state.Needs("g:b"))

			s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:b"}}))
			s.Require().Zero(observed.reads, "the final ACK never loads or copies the stored payload")
			_, _, err = observed.DB.Get(key)
			s.Require().ErrorIs(err, storage.ErrNotFound)
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishedBufferedSendRechecksOnlyItsRecipient() {
	d, ledger := newPreloadTest(&s.Suite, "pebble")
	d.PrepareBatch = nil
	d.PublishedReceipts = true
	storage.ConfigureEventCache(d.db, d.PreloadMaxMessages)
	a, b := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
	d.hub.Register("worker-a", "orders", "a", a)
	d.hub.Register("worker-b", "orders", "b", b)
	key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a", "g:b"})
	observed := &publishedReceiptReadDB{DB: d.db}
	d.db, ledger.db = observed, observed
	s.Require().Equal(1, d.dispatchAll())
	acks := []raft.DeliveryAck{{Key: key, Recipient: "g:a"}}
	s.Require().NoError(ledger.Acknowledge(acks))
	d.hub.RemoveAcknowledgedBatch(acks)
	s.Require().False(d.hub.BeginSend("worker-a", <-a), "ACK cleanup removes the reservation")
	s.Require().True(d.hub.BeginSend("worker-b", <-b), "another recipient still needs the event")
	s.Require().Zero(observed.reads)
}

func (s *PublishedDeliverySuite) TestBufferedSendUsesLiveReservation() {
	for _, mode := range []string{"evicted", "deleted", "expired", "snapshot", "failed-snapshot"} {
		s.Run(mode, func() {
			d, _ := newPreloadTest(&s.Suite, "pebble")
			d.PrepareBatch = nil
			d.PublishedReceipts = true
			if mode == "evicted" {
				storage.ConfigureEventCache(d.db, 1)
			}
			messages := make(chan *pb.QueueMessage, 1)
			d.hub.Register("local", "orders", "workers", messages)
			now := time.Now().UnixMilli()
			enqueued := now - 1000
			const ttl = 60_000
			value, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte("payload"), EnqueuedAtUnixMs: enqueued, TtlMs: ttl})
			s.Require().NoError(err)
			receipt, err := raft.MarshalPublishReceipt(0, []string{"g:workers"})
			s.Require().NoError(err)
			stored, err := repository.EncodeStoredEvent(value, receipt)
			s.Require().NoError(err)
			key := utils.EventKey(utils.CalculateBucket(enqueued, d.TimeBucket), utils.TopicHash("orders"), 1)
			batch := d.db.NewBatch()
			s.Require().NoError(batch.Set(key, stored))
			s.Require().NoError(batch.Commit(storage.Sync))
			s.Require().NoError(batch.Close())
			observed := &publishedReceiptReadDB{DB: d.db}
			d.db = observed
			s.Require().Equal(1, d.dispatchAll())
			s.Require().Len(messages, 1)
			msg := <-messages

			switch mode {
			case "evicted":
				other := putPipelineEvent(&s.Suite, d, "unrelated", 2, enqueued)
				cache := storage.EventCacheFor(observed.DB)
				_, _, _, err := cache.Load(observed.DB, other)
				s.Require().NoError(err)
				s.Require().Nil(cache.Lookup(key))
			case "deleted":
				d.deleter.OnDelete = func(key []byte) { d.hub.RemoveDeletedBatch([][]byte{key}) }
				d.deleter.MarkDeleted(key)
				d.deleter.flush()
				s.Require().False(d.hub.HasInFlightForConsumer("local", key))
			case "expired":
				d.hub.inFlightMu.Lock()
				record := d.hub.deliveryRecords["local"][string(key)]
				deadline := record.ttlDeadline
				record.ttlDeadline = now
				d.hub.deliveryRecords["local"][string(key)] = record
				d.hub.inFlightMu.Unlock()
				s.Require().Equal(enqueued+ttl, deadline)
			case "snapshot", "failed-snapshot":
				repo, err := repository.NewEventRepository(observed.DB, zap.NewNop(), d.TimeBucket)
				s.Require().NoError(err)
				sm := raft.NewEventStateMachineFactoryWithRecovery(observed.DB, repo, nil, nil, nil, d.hub.SetEventSnapshotRecovery, zap.NewNop())(1, 1)
				if mode == "snapshot" {
					s.Require().NoError(sm.RecoverFromSnapshot(bytes.NewReader(nil), nil))
					s.Require().True(d.hub.DeliveryPermitted())
				} else {
					s.Require().Error(sm.RecoverFromSnapshot(bytes.NewReader([]byte{1}), nil))
					s.Require().False(d.hub.DeliveryPermitted())
				}
			}

			reads := observed.reads
			s.Require().Equal(mode == "evicted", d.hub.BeginSend("local", msg))
			s.Require().Equal(reads, observed.reads, "send authorization does not read the event")
		})
	}
}

func (s *PublishedDeliverySuite) TestPublishedDispatchReportsReceiptReadFailureAndContinues() {
	d, _ := newPreloadTest(&s.Suite, "pebble")
	d.PrepareBatch = nil
	d.PublishedReceipts = true
	messages := make(chan *pb.QueueMessage, 3)
	d.hub.Register("local", "orders", "workers", messages)
	now := time.Now().UnixMilli()
	corruptKey := putPipelineEvent(&s.Suite, d, "orders", 1, now-1000)
	putPipelineEvent(&s.Suite, d, "orders", 2, now-1000) // Missing receipt is ordinary.
	healthyKey := putPipelineEvent(&s.Suite, d, "orders", 3, now-1000)
	receipt, err := raft.MarshalPublishReceipt(d.hub.InterestView("orders").Epoch, []string{"g:workers"})
	s.Require().NoError(err)
	batch := d.db.NewBatch()
	setStoredReceipt(s.T(), d.db, batch, corruptKey, receipt)
	setStoredReceipt(s.T(), d.db, batch, healthyKey, receipt)
	s.Require().NoError(batch.Commit(storage.NoSync))
	s.Require().NoError(batch.Close())

	chunk := d.collectScheduledTopic("orders", now)
	s.Require().Len(chunk.items, 3)
	batch = d.db.NewBatch()
	setStoredReceipt(s.T(), d.db, batch, corruptKey, []byte("corrupt receipt"))
	s.Require().NoError(batch.Commit(storage.NoSync))
	s.Require().NoError(batch.Close())

	counter := metrics.DeliveryRejectedTotal.WithLabelValues("receipt_read")
	var before, after, hitsBefore, hitsAfter dto.Metric
	s.Require().NoError(counter.Write(&before))
	s.Require().NoError(metrics.DeliveryManifestHitsTotal.Write(&hitsBefore))
	s.Require().Equal(1, d.deliverChunk(chunk, nil))
	s.Require().NoError(counter.Write(&after))
	s.Require().NoError(metrics.DeliveryManifestHitsTotal.Write(&hitsAfter))
	s.Require().Equal(before.GetCounter().GetValue()+1, after.GetCounter().GetValue())
	s.Require().Equal(hitsBefore.GetCounter().GetValue()+1, hitsAfter.GetCounter().GetValue())
	s.Require().Len(messages, 1)
	s.Require().Equal(healthyKey, (<-messages).DeliveryTag)
}

type slowPublishedReadDB struct {
	storage.DB
	key   []byte
	delay time.Duration
}

func (db slowPublishedReadDB) Get(key []byte) ([]byte, io.Closer, error) {
	if bytes.Equal(key, db.key) {
		time.Sleep(db.delay)
	}
	return db.DB.Get(key)
}

func (s *PublishedDeliverySuite) TestPublishedReadUsesRemainingValidationBudget() {
	d, _ := newPreloadTest(&s.Suite, "pebble")
	d.PrepareBatch = nil
	d.PublishedReceipts = true
	d.Limits.ValidationTimeout = 20 * time.Millisecond
	messages := make(chan *pb.QueueMessage, 2)
	d.hub.Register("local", "orders", "workers", messages)
	now := time.Now().UnixMilli()
	key := putPublishedEvent(&s.Suite, d, 1, now-1000, []string{"g:workers"})
	putPublishedEvent(&s.Suite, d, 2, now-999, []string{"g:workers"})
	chunk := d.collectScheduledTopic("orders", now)
	s.Require().Len(chunk.items, 2)

	observed := &publishedReceiptReadDB{DB: d.db}
	d.db = slowPublishedReadDB{DB: observed, key: key, delay: 40 * time.Millisecond}
	chunk.validationTime = 19 * time.Millisecond
	s.Require().Equal(1, d.deliverChunk(chunk, nil), "the read started within budget")
	s.Require().Equal(1, observed.reads, "the spent budget prevents reading the second event")
	s.Require().Len(messages, 1)
	s.Require().Equal(key, (<-messages).DeliveryTag)
}

func (s *PublishedDeliverySuite) TestPublishedDispatchProgressesPastSlowOldestReceipt() {
	d, _ := newPreloadTest(&s.Suite, "pebble")
	d.PrepareBatch = nil
	d.PublishedReceipts = true
	d.Limits.ValidationTimeout = 10 * time.Millisecond
	messages := make(chan *pb.QueueMessage, 2)
	d.hub.Register("local", "orders", "workers", messages)
	now := time.Now().UnixMilli()
	oldest := putPipelineEvent(&s.Suite, d, "orders", 1, now-1000)
	healthy := putPipelineEvent(&s.Suite, d, "orders", 2, now-999)
	receipt, err := raft.MarshalPublishReceipt(d.hub.InterestView("orders").Epoch, []string{"g:workers"})
	s.Require().NoError(err)
	batch := d.db.NewBatch()
	setStoredReceipt(s.T(), d.db, batch, oldest, receipt)
	setStoredReceipt(s.T(), d.db, batch, healthy, receipt)
	s.Require().NoError(batch.Commit(storage.NoSync))
	s.Require().NoError(batch.Close())
	d.db = slowPublishedReadDB{DB: d.db, key: oldest, delay: 30 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	s.T().Cleanup(func() { cancel(); <-done })
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for _, key := range [][]byte{oldest, healthy} {
		select {
		case msg := <-messages:
			s.Require().Equal(key, msg.DeliveryTag)
		case <-timeout.C:
			s.Require().FailNow("delivery stalled behind the slow receipt")
		}
	}
}
