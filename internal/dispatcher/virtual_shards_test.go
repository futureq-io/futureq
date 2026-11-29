package dispatcher

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	storagepb "github.com/futureq-io/protocol/proto/go/storage"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"
)

type VirtualShardsSuite struct {
	suite.Suite
}

func TestVirtualShardsSuite(t *testing.T) {
	suite.Run(t, new(VirtualShardsSuite))
}

func (s *VirtualShardsSuite) TestVirtualShardReplicaRebalancePreservesOldTagAndFanout() {
	c := newReplicaTestCluster(&s.Suite)
	for id, node := range c.nodes {
		node.hub.SetLocalReplica(id)
	}
	c.subscribe(1, "old", "workers")
	worker := c.subscribe(2, "remaining", "workers")
	universal := c.subscribe(3, "audit", "")
	c.activate()

	now := time.Now().Add(-time.Minute).UnixMilli()
	value, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", EnqueuedAtUnixMs: now})
	s.Require().NoError(err)
	hash := utils.TopicHash("orders")
	bucket := utils.CalculateBucket(now, time.Second)
	const oldSlot, newSlot = 2, 2*utils.MaxVirtualShards - 1
	cmd, err := raft.MarshalStoreBatchCmd([]raft.StoreBatchItem{
		{ID: 1, Bucket: bucket, ShardSlot: oldSlot, TopicHash: hash, Msg: value},
		{ID: 2, Bucket: bucket, ShardSlot: newSlot, TopicHash: hash, Msg: value},
	})
	s.Require().NoError(err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = c.nodes[1].nh.SyncPropose(ctx, c.nodes[1].nh.GetNoOPSession(replicaTestShard), cmd)
	s.Require().NoError(err)
	c.sync()
	oldKey := utils.ShardStorageBucket(oldSlot, bucket).EventKey(hash, 1)
	newKey := utils.ShardStorageBucket(newSlot, bucket).EventKey(hash, 2)
	for _, node := range c.nodes {
		stored, closer, err := node.db.Get(newKey)
		s.Require().NoError(err)
		s.Require().Equal(value, stored)
		s.Require().NoError(closer.Close())
	}
	s.Require().Eventually(func() bool { return c.nodes[2].dispatcher.dispatchAll() == 1 }, 5*time.Second, 20*time.Millisecond)
	newMessage := receiveReplicaMessage(&s.Suite, worker)
	s.Require().Equal(newKey, newMessage.DeliveryTag)
	c.ack(2, "remaining", "workers", newMessage)

	var audited [][]byte
	s.Require().Eventually(func() bool {
		c.nodes[3].dispatcher.dispatchAll()
		for len(universal) > 0 {
			msg := <-universal
			audited = append(audited, msg.DeliveryTag)
			c.ack(3, "audit", "", msg)
		}
		return len(audited) >= 2
	}, 5*time.Second, 20*time.Millisecond)
	s.Require().ElementsMatch([][]byte{oldKey, newKey}, audited)

	c.nodes[1].hub.Unregister("old")
	s.Require().NoError(c.nodes[1].svc.ChangeConsumer(ctx, replicaTestShard, "orders", "workers", metadata.ConsumerMember{ID: "old", NodeID: 1}, false))
	c.activate()
	s.Require().Eventually(func() bool { return c.nodes[2].dispatcher.dispatchAll() == 1 }, 5*time.Second, 20*time.Millisecond)
	oldMessage := receiveReplicaMessage(&s.Suite, worker)
	s.Require().Equal(oldKey, oldMessage.DeliveryTag)
	c.ack(2, "remaining", "workers", oldMessage)
	c.sync()
	for _, node := range c.nodes {
		for _, key := range [][]byte{oldKey, newKey} {
			_, _, err := node.db.Get(key)
			s.Require().ErrorIs(err, storage.ErrNotFound)
		}
	}
}

func (s *VirtualShardsSuite) TestVirtualShardDispatchUsesLocalRoundRobin() {
	members := []metadata.ConsumerMember{{ID: "a", NodeID: 1}, {ID: "b", NodeID: 1}, {ID: "c", NodeID: 2}}
	hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	hub.SetLocalReplica(1)
	hub.SetGroupMembership(func(_, _ string) []metadata.ConsumerMember { return members })
	first, second, uncommitted := make(chan *pb.QueueMessage, 2), make(chan *pb.QueueMessage, 2), make(chan *pb.QueueMessage, 2)
	hub.Register("a", "orders", "workers", first)
	hub.Register("b", "orders", "workers", second)
	hub.Register("joining", "orders", "workers", uncommitted)
	for id, expected := range []chan *pb.QueueMessage{first, second, first, second} {
		// One shard, with IDs that always give the same legacy modulo owner.
		key := utils.ShardStorageBucket(64, 1).EventKey(utils.TopicHash("orders"), uint64(3*id+1))
		msg := &pb.QueueMessage{Topic: "orders", DeliveryTag: key}
		s.Require().Equal([]string{"workers"}, hub.DispatchToTopic("orders", msg, key))
		s.Require().Equal(key, receiveReplicaMessage(&s.Suite, expected).DeliveryTag)
	}
	remote := utils.ShardStorageBucket(127, 1).EventKey(utils.TopicHash("orders"), 5)
	s.Require().Empty(hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, remote))
	s.Require().Empty(uncommitted)
}

func (s *VirtualShardsSuite) TestReplicaCountDistributionSkipsEmptyReplicas() {
	members := []metadata.ConsumerMember{{ID: "a", NodeID: 1}, {ID: "b", NodeID: 1}, {ID: "c", NodeID: 3}}
	policy := metadata.ShardDistributionReplicaCount
	first, end := describeReplica(members, 1, policy).shardRange(64)
	s.Require().Equal([2]int{0, 32}, [2]int{first, end})
	first, end = describeReplica(members, 2, policy).shardRange(64)
	s.Require().Equal([2]int{0, 0}, [2]int{first, end})
	first, end = describeReplica(members, 3, policy).shardRange(64)
	s.Require().Equal([2]int{32, 64}, [2]int{first, end})
	// An unsharded key uses the same weights, with the ID selecting a replica.
	for id := uint64(0); id < 4; id++ {
		key := utils.EventKey(1, 1, id)
		s.Require().Equal(id%2 == 0, describeReplica(members, 1, policy).owns(0, 0, key))
		s.Require().False(describeReplica(members, 2, policy).owns(0, 0, key))
		s.Require().Equal(id%2 == 1, describeReplica(members, 3, policy).owns(0, 0, key))
	}
}

func (s *VirtualShardsSuite) TestShardDistributionRebalancesQueuedDelivery() {
	c := newReplicaTestCluster(&s.Suite)
	c.nodes[1].hub.SetDeliveryTimeout(10 * time.Second)
	for id, node := range c.nodes {
		node.hub.SetLocalReplica(id)
		node.hub.SetShardDistribution(node.sm.ShardDistribution)
	}
	first := c.subscribe(1, "first", "workers")
	c.subscribe(1, "second", "workers")
	other := c.subscribe(2, "other", "workers")
	c.activate()
	at := time.Now().Add(-time.Minute).UnixMilli()
	data, err := proto.Marshal(&storagepb.StoredMessage{Topic: "orders", EnqueuedAtUnixMs: at})
	s.Require().NoError(err)
	// Shard 36 belongs to replica 1 at 42/22 and replica 2 at 32/32.
	bucket := utils.CalculateBucket(at, time.Second)
	cmd, err := raft.MarshalStoreBatchCmd([]raft.StoreBatchItem{{ID: 1, Bucket: bucket, ShardSlot: 64 + 36, TopicHash: utils.TopicHash("orders"), Msg: data}})
	s.Require().NoError(err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err = c.nodes[1].nh.SyncPropose(ctx, c.nodes[1].nh.GetNoOPSession(replicaTestShard), cmd)
	s.Require().NoError(err)
	c.sync()
	s.Require().Eventually(func() bool { return c.nodes[1].dispatcher.dispatchAll() == 1 }, 5*time.Second, 20*time.Millisecond)
	previous := receiveReplicaMessage(&s.Suite, first)
	s.Require().Zero(c.nodes[2].dispatcher.dispatchAll())

	for _, node := range c.nodes {
		node.coordinator.ShardDistribution = metadata.ShardDistributionReplicaCount
	}
	s.Require().Eventually(func() bool {
		for _, node := range c.nodes {
			if err := node.coordinator.Tick(ctx, time.Now()); err != nil {
				return false
			}
		}
		_, pending, _ := c.nodes[2].sm.ConsumerStatus(2)
		return pending && c.nodes[2].sm.ShardDistribution() == metadata.ShardDistributionReplicaCount
	}, 5*time.Second, 20*time.Millisecond)
	s.Require().Zero(c.nodes[2].dispatcher.dispatchAll(), "new owner must wait for the old assignment to drain")
	c.sync()
	s.Require().False(c.nodes[1].hub.CanSend("first", previous))
	s.Require().True(c.nodes[1].hub.RemoveInFlightForConsumer("first", previous.DeliveryTag))
	c.activate()
	s.Require().Eventually(func() bool { return c.nodes[2].dispatcher.dispatchAll() == 1 }, 5*time.Second, 20*time.Millisecond)
	reassigned := receiveReplicaMessage(&s.Suite, other)
	s.Require().Equal(previous.DeliveryTag, reassigned.DeliveryTag)
	c.ack(2, "other", "workers", reassigned)
	c.sync()
	for _, node := range c.nodes {
		_, _, err := node.db.Get(previous.DeliveryTag)
		s.Require().ErrorIs(err, storage.ErrNotFound)
	}
}

func (s *VirtualShardsSuite) TestShardAssignmentCacheTracksCommittedAndLocalMembership() {
	hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	hub.SetLocalReplica(1)
	const epoch = 4
	hub.SetDeliveryFence(func() (uint64, bool) { return epoch, true }, time.Second)
	members := []metadata.ConsumerMember{{ID: "first", NodeID: 1}}
	builds := 0
	hub.SetGroupMembership(func(_, _ string) []metadata.ConsumerMember { return members })
	hub.SetDeliveryView(func(string) metadata.TopicDeliveryView {
		builds++
		return metadata.TopicDeliveryView{
			Active: true, Epoch: epoch, Recipients: []string{"g:workers"},
			Groups: map[string][]metadata.ConsumerMember{"workers": members},
		}
	})
	hub.GrantDeliveryPermit(epoch, time.Now())
	first, joining := make(chan *pb.QueueMessage, 2), make(chan *pb.QueueMessage, 2)
	hub.Register("first", "orders", "workers", first)
	hub.Register("joining", "orders", "workers", joining)
	key := func(id uint64) []byte { return utils.ShardStorageBucket(2, 1).EventKey(1, id) }
	for id := uint64(1); id <= 2; id++ {
		s.Require().True(hub.InterestView("orders").hasLocalOwner(key(id)))
		s.Require().Equal([]string{"workers"}, hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, key(id)))
		<-first
	}
	s.Require().Empty(joining)
	s.Require().Equal(1, builds, "discovery and sends reuse the same assignment")

	// A restored metadata snapshot can change membership at the same epoch.
	hub.WithConsumerBarrier(func() bool {
		members = []metadata.ConsumerMember{{ID: "joining", NodeID: 1}}
		return true
	})
	s.Require().Empty(hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, key(3)))
	hub.GrantDeliveryPermit(epoch, time.Now())
	s.Require().Equal([]string{"workers"}, hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, key(3)))
	s.Require().Len(joining, 1)
	s.Require().Empty(first)
	s.Require().Equal(2, builds)

	hub.Unregister("joining")
	s.Require().Empty(hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, key(4)))
	s.Require().Equal(3, builds)
}

func (s *VirtualShardsSuite) TestAssignedGroupFallsBackWhenSelectedWorkerQueueIsFull() {
	d, _ := newPipelineTest(&s.Suite)
	h := d.hub
	const topic, group = "orders", "workers"
	full, healthy := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
	h.Register("a-full", topic, group, full)
	h.Register("b-healthy", topic, group, healthy)
	members := []metadata.ConsumerMember{{ID: "a-full", NodeID: 1}, {ID: "b-healthy", NodeID: 1}}
	h.SetLocalReplica(1)
	h.SetGroupMembership(func(string, string) []metadata.ConsumerMember { return members })
	h.SetDeliveryFence(func() (uint64, bool) { return 9, true }, time.Second)
	h.SetDeliveryView(func(string) metadata.TopicDeliveryView {
		return metadata.TopicDeliveryView{Active: true, Epoch: 9, Groups: map[string][]metadata.ConsumerMember{group: members}}
	})
	h.GrantDeliveryPermit(9, time.Now())
	full <- &pb.QueueMessage{}
	msg := &pb.QueueMessage{Topic: topic}
	bucket := utils.ShardStorageBucket(2, 1)
	for i := range 10 {
		key := bucket.EventKey(utils.TopicHash(topic), uint64(i+1))
		s.Require().Equal([]string{group}, h.DispatchPrepared(topic, msg, key, nil))
		s.Require().Equal(key, receiveReplicaMessage(&s.Suite, healthy).DeliveryTag)
		s.Require().Empty(h.DispatchPrepared(topic, msg, key, nil), "the group's reservation prevents a duplicate")
		s.Require().Empty(healthy)
		s.Require().True(h.RemoveInFlightForConsumer("b-healthy", key))
	}
	s.Require().Len(full, 1)
}

func (s *VirtualShardsSuite) TestSaturatedGroupReportsOneWarningAndCanFallBack() {
	const topic, group = "orders", "workers"
	var logs bytes.Buffer
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logs), zap.WarnLevel)
	h := NewHub(NewRoundRobinStrategy(), zap.New(core), make(chan struct{}, 1))
	var lastQueue chan *pb.QueueMessage
	for i := range 1000 {
		queue := make(chan *pb.QueueMessage, 1)
		queue <- &pb.QueueMessage{}
		h.Register(fmt.Sprintf("worker-%04d", i), topic, group, queue)
		lastQueue = queue
	}
	key := utils.EventKey(0, utils.TopicHash(topic), 1)
	msg := &pb.QueueMessage{Topic: topic}
	s.Require().Empty(h.DispatchPrepared(topic, msg, key, nil))
	s.Require().Empty(h.groupInFlight)
	s.Require().Empty(h.deliveryRecords, "full queues never reserve a delivery")
	s.Require().Equal(1, bytes.Count(logs.Bytes(), []byte(`"level":"warn"`)))

	<-lastQueue
	s.Require().Equal([]string{group}, h.DispatchPrepared(topic, msg, key, nil))
	s.Require().Equal(key, receiveReplicaMessage(&s.Suite, lastQueue).DeliveryTag)
	s.Require().Len(h.groupInFlight, 1)
	s.Require().Empty(h.DispatchPrepared(topic, msg, key, nil))
	s.Require().Equal(1, bytes.Count(logs.Bytes(), []byte(`"level":"warn"`)), "fallback success and an existing reservation are quiet")
}

func (s *VirtualShardsSuite) TestReplicaGroupModuloAssignment() {
	members := []metadata.ConsumerMember{{ID: "a", NodeID: 1}, {ID: "b", NodeID: 1}, {ID: "c", NodeID: 2}}
	source := func(_, _ string) []metadata.ConsumerMember { return members }
	node1 := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	node2 := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	node1.SetGroupMembership(source)
	node2.SetGroupMembership(source)
	for _, item := range []struct {
		hub *Hub
		id  string
	}{{node1, "a"}, {node1, "b"}, {node2, "c"}} {
		item.hub.Register(item.id, "orders", "workers", make(chan *pb.QueueMessage, 8))
	}

	dispatch := func(id uint64) string {
		tag := utils.EventKey(0, utils.TopicHash("orders"), id)
		msg := &pb.QueueMessage{Topic: "orders", DeliveryTag: tag}
		node1.DispatchToTopic("orders", msg, tag)
		node2.DispatchToTopic("orders", msg, tag)
		for _, hub := range []*Hub{node1, node2} {
			for _, entry := range hub.byID {
				select {
				case <-entry.Ch:
					hub.RemoveInFlightForConsumer(entry.ID, tag)
					return entry.ID
				default:
				}
			}
		}
		return ""
	}
	for id, want := range []string{"a", "b", "c", "a", "b", "c"} {
		s.Require().Equal(want, dispatch(uint64(id)))
	}

	// A new node-2 member owns remainders 2 and 3 after activation.
	node2.Register("d", "orders", "workers", make(chan *pb.QueueMessage, 8))
	members = []metadata.ConsumerMember{{ID: "a", NodeID: 1}, {ID: "b", NodeID: 1}, {ID: "c", NodeID: 2}, {ID: "d", NodeID: 2}}
	for id, want := range []string{"a", "b", "c", "d"} {
		s.Require().Equal(want, dispatch(uint64(id)))
	}

	// A pending metadata barrier stops grouped delivery on every replica.
	members = nil
	s.Require().Empty(dispatch(100))
}

func (s *VirtualShardsSuite) TestReplicaUniversalConsumersKeepFanOutDuringGroupRebalance() {
	for range 2 {
		hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
		// No named group can deliver while its metadata rebalance is pending.
		hub.SetGroupMembership(func(_, _ string) []metadata.ConsumerMember { return nil })
		first := make(chan *pb.QueueMessage, 1)
		second := make(chan *pb.QueueMessage, 1)
		grouped := make(chan *pb.QueueMessage, 1)
		hub.Register("first", "orders", "", first)
		hub.Register("second", "orders", "", second)
		hub.Register("worker", "orders", "workers", grouped)
		msg := &pb.QueueMessage{Topic: "orders"}
		s.Require().Equal([]string{"", ""}, hub.DispatchToTopic("orders", msg, []byte("tag")))
		s.Require().Equal(msg.Topic, (<-first).Topic)
		s.Require().Equal(msg.Topic, (<-second).Topic)
		s.Require().Empty(grouped)
		s.Require().Zero(hub.GroupInFlightCount(), "universal deliveries do not block named group rebalances")
	}
}
