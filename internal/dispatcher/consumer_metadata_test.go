package dispatcher

import (
	"context"
	"strings"
	"testing"
	"time"

	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/internal/subscriptions"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	storagepb "github.com/futureq-io/protocol/proto/go/storage"
	"github.com/futureq-io/stormoar/v4/statemachine"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type ConsumerMetadataSuite struct {
	suite.Suite
}

func TestConsumerMetadataSuite(t *testing.T) {
	suite.Run(t, new(ConsumerMetadataSuite))
}

func (s *ConsumerMetadataSuite) TestAsyncConsumerRemovalPreservesReplacementAndRebalances() {
	c := newReplicaTestCluster(&s.Suite)
	c.subscribe(1, "old-stream", "workers")
	c.subscribe(2, "replacement-stream", "workers")
	c.activate()
	n := c.nodes[1]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.svc.Run(ctx); close(done) }()
	s.T().Cleanup(func() { cancel(); <-done })
	s.Require().NoError(n.hub.WithConsumerRegistry(func() error {
		n.hub.Unregister("old-stream")
		n.svc.RemoveConsumerAsync(replicaTestShard, "orders", "workers", metadata.ConsumerMember{ID: "old-stream", NodeID: 1})
		return nil
	}))
	s.Require().Eventually(func() bool {
		return !n.sm.ConsumerPresent("orders", "workers", "old-stream")
	}, 3*time.Second, time.Millisecond)
	c.activate()
	for _, node := range c.nodes {
		s.Require().False(node.sm.ConsumerPresent("orders", "workers", "old-stream"))
		s.Require().True(node.sm.ConsumerPresent("orders", "workers", "replacement-stream"))
		_, active := node.sm.ConsumerVersion()
		s.Require().True(active)
	}
}

func (s *ConsumerMetadataSuite) TestConsumerReconciliationRepairsUncertainRegistrationAndRemoval() {
	c := newReplicaTestCluster(&s.Suite)
	c.activate() // every coordinator reconciles an empty registry successfully
	n := c.nodes[1]
	change := func(svc *metadata.Service, id string, add bool) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return svc.ChangeConsumer(ctx, replicaTestShard, "orders", "workers", metadata.ConsumerMember{ID: id, NodeID: 1}, add)
	}
	lostResponse := metadata.NewService(n.nh, func(ctx context.Context, cmd []byte) error {
		_, err := n.nh.SyncPropose(ctx, n.nh.GetNoOPSession(metadata.MetadataShardID), cmd)
		if err != nil {
			return err
		}
		return context.DeadlineExceeded // committed add, response lost to the subscriber
	}, zap.NewNop())
	failedRemoval := metadata.NewService(n.nh, func(context.Context, []byte) error {
		return context.DeadlineExceeded // removal never commits
	}, zap.NewNop())
	for _, id := range []string{"uncertain-add", "uncertain-remove"} {
		n.hub.Register(id, "orders", "workers", make(chan *pb.QueueMessage, 1))
		if id == "uncertain-add" {
			s.Require().ErrorIs(change(lostResponse, id, true), context.DeadlineExceeded)
		} else {
			s.Require().NoError(change(n.svc, id, true))
			s.Require().ErrorIs(change(failedRemoval, id, false), context.DeadlineExceeded)
		}
		n.hub.Unregister(id)
	}
	c.sync()
	s.Require().Empty(n.hub.LocalConsumerIDs())
	s.Require().True(n.sm.ConsumerPresent("orders", "workers", "uncertain-add"))
	s.Require().True(n.sm.ConsumerPresent("orders", "workers", "uncertain-remove"))
	// Force the normal reconciliation interval due without sleeping. The local
	// registry is still exactly the successful empty snapshot from c.activate.
	n.coordinator.lastReconcile = time.Now().Add(-6 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	s.Require().NoError(n.coordinator.Tick(ctx, time.Now()))
	cancel()
	c.activate()
	s.Require().False(n.sm.ConsumerPresent("orders", "workers", "uncertain-add"))
	s.Require().False(n.sm.ConsumerPresent("orders", "workers", "uncertain-remove"))
}

func (s *ConsumerMetadataSuite) TestConsumerCrashReassignsWithoutSubscriptionOrRaftMembershipChanges() {
	c := newReplicaTestCluster(&s.Suite)
	local := c.subscribe(1, "local", "workers")
	c.subscribe(3, "crashed", "workers")
	c.activate()
	key := c.publish(1) // modulo owner is node 3 while both subscriptions exist
	before, _ := c.nodes[1].sm.ConsumerVersion()
	c.stop(3)
	s.Require().Eventually(func() bool {
		for _, id := range []uint64{1, 2} {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := c.nodes[id].coordinator.Tick(ctx, time.Now())
			cancel()
			if err != nil {
				return false
			}
		}
		members := c.nodes[1].sm.ConsumerGroup("orders", "workers")
		return len(members) == 1 && members[0].ID == "local"
	}, 10*time.Second, 50*time.Millisecond)
	after, active := c.nodes[1].sm.ConsumerVersion()
	s.Require().True(active)
	s.Require().Greater(after, before)
	s.Require().Eventually(func() bool {
		return c.nodes[1].dispatcher.dispatchAll() == 1
	}, 3*time.Second, 20*time.Millisecond)
	s.Require().Equal(key, receiveReplicaMessage(&s.Suite, local).DeliveryTag)
	// Fencing changes delivery ownership, not Dragonboat membership.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	membership, err := c.nodes[1].nh.SyncGetShardMembership(ctx, replicaTestShard)
	cancel()
	s.Require().NoError(err)
	s.Require().Len(membership.Nodes, 3)

	// Losing quorum cannot authorize another liveness transition.
	c.stop(2)
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	s.Require().Error(c.nodes[1].coordinator.Tick(ctx, time.Now()))
	cancel()
	current, _ := c.nodes[1].sm.ConsumerVersion()
	s.Require().Equal(after, current)
}

func (s *ConsumerMetadataSuite) TestRaftDurableUniversalSubscriptionRestartAndRemoval() {
	c := newReplicaTestCluster(&s.Suite)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	serviceFor := func(node *replicaTestNode) *subscriptions.Service {
		service := subscriptions.New(node.db, 0, zap.NewNop())
		service.Propose = func(ctx context.Context, cmd []byte) (statemachine.Result, error) {
			return node.nh.SyncPropose(ctx, node.nh.GetNoOPSession(replicaTestShard), cmd)
		}
		return service
	}
	service := serviceFor(c.nodes[1])
	s.Require().NoError(service.CreateTopic(ctx, "orders", nil))
	group, err := service.Create(ctx, "orders", "workers", "")
	s.Require().NoError(err)
	universal, err := service.Create(ctx, "orders", "", "audit")
	s.Require().NoError(err)
	groupID := strings.TrimPrefix(group.Recipient, "g:")
	universalID := strings.TrimPrefix(universal.Recipient, "g:")
	a := c.subscribe(1, "worker", groupID)
	c.activate()
	c.sync()
	names, err := raft.ReadSubscriptionRecipients(c.nodes[1].db, "orders")
	s.Require().NoError(err)
	s.Require().ElementsMatch([]string{group.Recipient, universal.Recipient}, names)
	receipt, err := raft.MarshalPublishReceipt(0, names)
	s.Require().NoError(err)
	due := time.Now().Add(-time.Minute).UnixMilli()
	data, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", Payload: []byte("offline"), EnqueuedAtUnixMs: due})
	s.Require().NoError(err)
	bucket := utils.CalculateBucket(due, time.Second)
	cmd, err := raft.MarshalStoreDeliveryBatchCmd([]raft.StoreBatchItem{{ID: 707, Bucket: bucket, TopicHash: utils.TopicHash("orders"), Msg: data, Receipt: receipt}})
	s.Require().NoError(err)
	_, err = c.nodes[1].nh.SyncPropose(ctx, c.nodes[1].nh.GetNoOPSession(replicaTestShard), cmd)
	s.Require().NoError(err)
	for _, node := range c.nodes {
		reader := NewDeliveryLedger(node.db, nil, nil, nil)
		node.dispatcher.PrepareBatch = reader.PublishedBatch
	}
	c.sync()
	s.Require().Equal(1, c.nodes[1].dispatcher.dispatchAll())
	message := receiveReplicaMessage(&s.Suite, a)
	c.ack(1, "worker", groupID, message)
	c.sync()
	// Universal interest has never had a live connection and must survive restart.
	c.stop(2)
	c.start(2, true)
	reader := NewDeliveryLedger(c.nodes[2].db, nil, nil, nil)
	c.nodes[2].dispatcher.PrepareBatch = reader.PublishedBatch
	audit := c.subscribe(2, "audit-session", universalID)
	c.activate()
	c.sync()
	s.Require().Equal(1, c.nodes[2].dispatcher.dispatchAll())
	s.Require().Equal(message.DeliveryTag, receiveReplicaMessage(&s.Suite, audit).DeliveryTag)
	s.Require().NoError(service.Unsubscribe(ctx, "orders", "", "audit"))
	s.Require().NoError(service.Maintain(ctx, time.Now()))
	c.sync()
	for _, node := range c.nodes {
		_, _, err := node.db.Get(message.DeliveryTag)
		s.Require().ErrorIs(err, storage.ErrNotFound)
	}
	recreated, err := service.Create(ctx, "orders", "", "audit")
	s.Require().NoError(err)
	s.Require().NotEqual(universal.Recipient, recreated.Recipient)
	// The assignment can still contain a draining old worker; it cannot revive
	// durable interest or attach the deleted generation to new publications.
	_, live, _ := c.nodes[2].sm.DeliveryRecipients("orders")
	s.Require().Contains(live, metadata.DeliveryRecipient(universalID, ""))
	c.sync()
	names, err = raft.ReadSubscriptionRecipients(c.nodes[2].db, "orders")
	s.Require().NoError(err)
	s.Require().NotContains(names, universal.Recipient)
	s.Require().Contains(names, recreated.Recipient)
}
