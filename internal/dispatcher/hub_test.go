package dispatcher

import (
	"context"
	"errors"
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
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type HubSuite struct {
	suite.Suite
}

func TestHubSuite(t *testing.T) {
	suite.Run(t, new(HubSuite))
}

func (s *HubSuite) newHub(wakeCh chan struct{}) *Hub {
	return NewHub(NewRoundRobinStrategy(), zap.NewNop(), wakeCh)
}

func (s *HubSuite) newConsumer(id, topic, group string) *ConsumerEntry {
	return &ConsumerEntry{
		ID:    id,
		Topic: topic,
		Group: group,
		Ch:    make(chan *pb.QueueMessage, 16),
	}
}

// ─── ConsumerEntry ──────────────────────────────────────────────────────────

func (s *HubSuite) TestConsumerEntry_GroupKey_UniversalUnique() {
	require := s.Require()

	// Universal consumers (empty group) must each get a unique GroupKey.
	c1 := &ConsumerEntry{ID: "id-1", Topic: "t", Group: ""}
	c2 := &ConsumerEntry{ID: "id-2", Topic: "t", Group: ""}
	require.NotEqual(c1.GroupKey(), c2.GroupKey())
}

func (s *HubSuite) TestConsumerEntry_GroupKey_SameGroup_SameKey() {
	require := s.Require()

	c1 := &ConsumerEntry{ID: "a", Topic: "t", Group: "g1"}
	c2 := &ConsumerEntry{ID: "b", Topic: "t", Group: "g1"}
	require.Equal(c1.GroupKey(), c2.GroupKey())
}

func (s *HubSuite) TestConsumerEntry_IsUniversal() {
	require := s.Require()

	require.True((&ConsumerEntry{Group: ""}).IsUniversal())
	require.False((&ConsumerEntry{Group: "g1"}).IsUniversal())
}

// ─── Register / Unregister ──────────────────────────────────────────────────

func (s *HubSuite) TestRegister_SendsWakeSignal() {
	require := s.Require()

	wakeCh := make(chan struct{}, 1)
	h := s.newHub(wakeCh)

	h.Register("id-1", "topic", "group-1", make(chan *pb.QueueMessage, 1))

	select {
	case <-wakeCh:
		// OK
	default:
		require.Fail("expected wake signal on Register")
	}
}

func (s *HubSuite) TestRegister_TopicListedInActiveTopics() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	h.Register("id-1", "orders", "g1", make(chan *pb.QueueMessage, 1))

	topics := h.ActiveTopics()
	require.Contains(topics, "orders")
}

func (s *HubSuite) TestRegister_HasConsumers_True() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	require.False(h.HasConsumers())

	h.Register("id-1", "orders", "g1", make(chan *pb.QueueMessage, 1))
	require.True(h.HasConsumers())
}

func (s *HubSuite) TestUnregister_RemovesFromActiveTopics() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	h.Register("id-1", "orders", "g1", make(chan *pb.QueueMessage, 1))
	h.Unregister("id-1")

	require.Empty(h.ActiveTopics())
	require.False(h.HasConsumers())
}

func (s *HubSuite) TestUnregister_UnknownID_NoOp() {
	h := s.newHub(make(chan struct{}, 1))
	// Must not panic.
	h.Unregister("nonexistent")
}

// ─── DispatchToTopic ────────────────────────────────────────────────────────

func (s *HubSuite) TestDispatchToTopic_UnknownTopic_ReturnsZero() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	msg := &pb.QueueMessage{Topic: "nothing"}

	require.Empty(h.DispatchToTopic("nothing", msg, []byte("tag")))
}

func (s *HubSuite) TestDispatchToTopic_GroupedConsumer_ExactlyOneReceives() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))

	ch1 := make(chan *pb.QueueMessage, 1)
	ch2 := make(chan *pb.QueueMessage, 1)
	h.Register("c1", "orders", "g1", ch1)
	h.Register("c2", "orders", "g1", ch2)

	msg := &pb.QueueMessage{Topic: "orders", Payload: []byte("x")}
	sent := h.DispatchToTopic("orders", msg, []byte("tag"))
	require.Len(sent, 1, "only one consumer in the group should receive the message")
	require.Equal("g1", sent[0])

	// Exactly one of ch1, ch2 should have the message.
	got1 := len(ch1)
	got2 := len(ch2)
	require.Equal(1, got1+got2)
}

func (s *HubSuite) TestDispatchToTopic_UniversalConsumers_AllReceive() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))

	ch1 := make(chan *pb.QueueMessage, 1)
	ch2 := make(chan *pb.QueueMessage, 1)
	// Empty group → universal.
	h.Register("u1", "orders", "", ch1)
	h.Register("u2", "orders", "", ch2)

	msg := &pb.QueueMessage{Topic: "orders", Payload: []byte("x")}
	sent := h.DispatchToTopic("orders", msg, []byte("tag"))
	require.Len(sent, 2, "each universal consumer should receive a copy")
}

func (s *HubSuite) TestDispatchToTopic_MultipleGroups_EachGroupReceivesOne() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))

	chG1A := make(chan *pb.QueueMessage, 1)
	chG1B := make(chan *pb.QueueMessage, 1)
	chG2 := make(chan *pb.QueueMessage, 1)

	h.Register("c1", "orders", "g1", chG1A)
	h.Register("c2", "orders", "g1", chG1B)
	h.Register("c3", "orders", "g2", chG2)

	msg := &pb.QueueMessage{Topic: "orders"}
	sent := h.DispatchToTopic("orders", msg, []byte("tag"))
	require.Len(sent, 2, "one consumer per group → 2 groups → 2 sends")
	require.Contains(sent, "g1")
	require.Contains(sent, "g2")
}

func (s *HubSuite) TestDispatchToTopic_FullChannel_Skipped() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))

	// Buffer of 1, fill it before dispatch.
	ch := make(chan *pb.QueueMessage, 1)
	ch <- &pb.QueueMessage{Topic: "other"}

	h.Register("c1", "orders", "g1", ch)

	msg := &pb.QueueMessage{Topic: "orders"}
	sent := h.DispatchToTopic("orders", msg, []byte("tag"))
	require.Empty(sent, "full channel should be skipped without blocking")
}

// ─── RemoveInFlightForConsumer ──────────────────────────────────────────────

func (s *HubSuite) TestRemoveInFlightForConsumer_RemovesMatchingKey() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))

	ch := make(chan *pb.QueueMessage, 2)
	h.Register("c1", "orders", "g1", ch)

	// Two successful dispatches → two keys in flight.
	msg := &pb.QueueMessage{Topic: "orders"}
	key1 := []byte("key-1")
	key2 := []byte("key-2")
	h.DispatchToTopic("orders", msg, key1)
	h.DispatchToTopic("orders", msg, key2)

	require.Len(h.inFlightByConsumer["c1"], 2)

	h.RemoveInFlightForConsumer("c1", key1)
	require.Len(h.inFlightByConsumer["c1"], 1)
	require.Equal(key2, h.inFlightByConsumer["c1"][0])
}

func (s *HubSuite) TestRemoveInFlightForConsumer_UnknownConsumer_NoOp() {
	h := s.newHub(make(chan struct{}, 1))
	h.RemoveInFlightForConsumer("nobody", []byte("key"))
	// Must not panic.
}

// ─── GroupsForTopic ─────────────────────────────────────────────────────────

func (s *HubSuite) TestGroupsForTopic_OnlyGroupedConsumers() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	h.Register("c1", "orders", "g1", make(chan *pb.QueueMessage, 1))
	h.Register("c2", "orders", "g2", make(chan *pb.QueueMessage, 1))
	h.Register("u1", "orders", "", make(chan *pb.QueueMessage, 1)) // universal

	groups := h.GroupsForTopic("orders")
	require.Len(groups, 2)
	require.Contains(groups, "g1")
	require.Contains(groups, "g2")
}

func (s *HubSuite) TestGroupsForTopic_UnknownTopic_ReturnsNil() {
	require := s.Require()

	h := s.newHub(make(chan struct{}, 1))
	require.Nil(h.GroupsForTopic("missing"))
}

// ─── RoundRobinStrategy ──────────────────────────────────────────────────────

func (s *HubSuite) TestRoundRobinStrategy_EmptyCandidates_ReturnsNil() {
	require := s.Require()

	strategy := NewRoundRobinStrategy()
	require.Nil(strategy.Select(nil, &pb.QueueMessage{}))
}

func (s *HubSuite) TestRoundRobinStrategy_CyclesThroughConsumers() {
	require := s.Require()

	strategy := NewRoundRobinStrategy()

	c1 := &ConsumerEntry{ID: "c1", Topic: "t", Group: "g"}
	c2 := &ConsumerEntry{ID: "c2", Topic: "t", Group: "g"}
	c3 := &ConsumerEntry{ID: "c3", Topic: "t", Group: "g"}

	candidates := []*ConsumerEntry{c1, c2, c3}

	// Call Select 6 times — each candidate should be picked exactly twice.
	counts := make(map[string]int)
	for i := 0; i < 6; i++ {
		sel := strategy.Select(candidates, &pb.QueueMessage{})
		require.NotNil(sel)
		counts[sel.ID]++
	}

	require.Equal(2, counts["c1"])
	require.Equal(2, counts["c2"])
	require.Equal(2, counts["c3"])
}

func (s *HubSuite) TestRoundRobinStrategy_PerGroupCountersAreIndependent() {
	require := s.Require()

	strategy := NewRoundRobinStrategy()

	g1a := &ConsumerEntry{ID: "g1a", Topic: "t", Group: "g1"}
	g1b := &ConsumerEntry{ID: "g1b", Topic: "t", Group: "g1"}

	g2a := &ConsumerEntry{ID: "g2a", Topic: "t", Group: "g2"}
	g2b := &ConsumerEntry{ID: "g2b", Topic: "t", Group: "g2"}

	// First call in g1 → g1a; first call in g2 → g2a.
	require.Equal("g1a", strategy.Select([]*ConsumerEntry{g1a, g1b}, nil).ID)
	require.Equal("g2a", strategy.Select([]*ConsumerEntry{g2a, g2b}, nil).ID)

	// Second call in g1 → g1b; second in g2 → g2b.
	require.Equal("g1b", strategy.Select([]*ConsumerEntry{g1a, g1b}, nil).ID)
	require.Equal("g2b", strategy.Select([]*ConsumerEntry{g2a, g2b}, nil).ID)
}

func (s *HubSuite) TestStandaloneRestartRetiresUniversalReceiptsAndPreservesNamedGroups() {
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			root := s.T().TempDir()
			open := func() storage.DB {
				var db storage.DB
				var err error
				if engine == "pebble" {
					db, err = storage.NewPebble(config.Pebble{Mode: "disk", DataDir: root, WALEnabled: true}, zap.NewNop())
				} else {
					db, err = storage.NewBoltDB(config.Bolt{File: filepath.Join(root, "events.db")})
				}
				s.Require().NoError(err)
				return db
			}
			setup := func(db storage.DB) (*Dispatcher, *DeliveryLedger) {
				wake := make(chan struct{}, 1)
				hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), wake)
				s.Require().NoError(hub.RestoreStandaloneEpoch(db))
				ledger := NewDeliveryLedger(db, hub.LocalDeliveryRecipients, NewDirectDeleteBackend(db, zap.NewNop()), nil)
				d := NewDispatcher(db, hub, NewDeleter(ledger, time.Hour, zap.NewNop()), time.Millisecond, time.Second, wake, zap.NewNop())
				d.TimeBucket = time.Millisecond
				d.PrepareBatch, d.MaintenanceRecipients = ledger.PrepareBatch, hub.LocalDeliveryRecipients
				return d, ledger
			}
			db := open()
			d, _ := setup(db)
			d.hub.registryEpoch = 100 // receipts from a process with substantial subscription churn
			d.hub.Register("old-universal", "universal", "", make(chan *pb.QueueMessage, 1))
			d.hub.Register("old-mixed", "mixed", "", make(chan *pb.QueueMessage, 1))
			d.hub.Register("old-worker", "mixed", "workers", make(chan *pb.QueueMessage, 1))
			due := time.Now().Add(-time.Second).UnixMilli()
			universalKey := putPipelineEvent(&s.Suite, d, "universal", 1, due)
			mixedKey := putPipelineEvent(&s.Suite, d, "mixed", 2, due)
			s.Require().Equal(2, d.dispatchAll())
			oldEpoch := d.hub.registryEpoch
			s.Require().NoError(db.Close())

			db = open()
			defer db.Close() //nolint:errcheck
			d, ledger := setup(db)
			s.Require().Greater(d.hub.registryEpoch, oldEpoch)
			chunk := d.collectMaintenance() // cleanup also works before any new subscription
			s.Require().Len(chunk.items, 2)
			_, err := d.prepareChunk(context.Background(), chunk)
			s.Require().NoError(err)
			_, _, err = db.Get(universalKey)
			s.Require().ErrorIs(err, storage.ErrNotFound)
			state, err := raft.ReadDeliveryState(db, mixedKey)
			s.Require().NoError(err)
			s.Require().True(state.Needs("g:workers"))
			s.Require().False(state.Needs("u:old-mixed"))
			worker, universal := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
			d.hub.Register("new-worker", "mixed", "workers", worker)
			d.hub.Register("new-universal", "mixed", "", universal)
			s.Require().Equal(1, d.dispatchAll())
			s.Require().Len(worker, 1)
			s.Require().Empty(universal, "new subscriptions do not join a prepared message")
			s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: mixedKey, Recipient: "g:workers"}}))
			_, _, err = db.Get(mixedKey)
			s.Require().ErrorIs(err, storage.ErrNotFound)
		})
	}
}

func (s *HubSuite) TestStandaloneEpochDoesNotIgnoreCorruptReceipts() {
	d, _ := newPipelineTest(&s.Suite)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
	batch := d.db.NewBatch()
	defer batch.Close() //nolint:errcheck
	setStoredReceipt(s.T(), d.db, batch, key, []byte("invalid receipt"))
	s.Require().NoError(batch.Commit(storage.Sync))
	s.Require().Error(d.hub.RestoreStandaloneEpoch(d.db))
	data, err := proto.Marshal(&deliverypb.DeliveryReceipt{Epoch: ^uint64(0)})
	s.Require().NoError(err)
	data = append([]byte{'F', 'Q', 'R', 1}, data...)
	batch = d.db.NewBatch()
	defer batch.Close() //nolint:errcheck
	setStoredReceipt(s.T(), d.db, batch, key, data)
	s.Require().NoError(batch.Commit(storage.Sync))
	s.Require().ErrorContains(d.hub.RestoreStandaloneEpoch(d.db), "exhausted")
}

func (s *HubSuite) TestLargerConsumerQueueCanFillPastLegacyTrackingLimit() {
	d, _ := newPipelineTest(&s.Suite)
	ch := make(chan *pb.QueueMessage, 2048)
	d.hub.Register("local", "orders", "workers", ch)
	for id := uint64(0); id < 2048; id++ {
		s.Require().NotEmpty(d.hub.DispatchToTopic("orders", &pb.QueueMessage{}, utils.EventKey(1, 2, id)))
	}
	s.Require().Len(ch, 2048)
	s.Require().Len(d.hub.deliveryRecords["local"], 2048)
	s.Require().Empty(d.hub.DispatchToTopic("orders", &pb.QueueMessage{}, utils.EventKey(1, 2, 2048)))
}

func (s *HubSuite) TestImmutableOwnershipViewIncludesEveryGroupAndUniversalInterest() {
	d, _ := newPipelineTest(&s.Suite)
	h := d.hub
	h.Register("a-local", "orders", "a", make(chan *pb.QueueMessage, 1))
	h.Register("b-local", "orders", "b", make(chan *pb.QueueMessage, 1))
	h.Register("u-local", "orders", "", make(chan *pb.QueueMessage, 1))
	h.SetDeliveryFence(func() (uint64, bool) { return 9, true }, time.Second)
	h.SetDeliveryView(func(string) metadata.TopicDeliveryView {
		return metadata.TopicDeliveryView{Epoch: 9, Active: true, Recipients: []string{"g:a", "g:b", "u:remote", "u:u-local"}, Groups: map[string][]metadata.ConsumerMember{
			"a": {{ID: "a-local"}, {ID: "a-remote"}},
			"b": {{ID: "b-remote"}, {ID: "b-local"}},
			"":  {{ID: "u-local"}, {ID: "remote"}},
		}}
	})
	h.GrantDeliveryPermit(9, time.Now())
	view := h.InterestView("orders")
	s.Require().True(view.Active)
	s.Require().Equal([]string{"g:a", "g:b", "u:remote", "u:u-local"}, view.Recipients, "local filtering retains global interests")
	ownerIDs := func(id uint64) []string {
		var ids []string
		for owner := range view.localOwners(utils.EventKey(1, 2, id)) {
			ids = append(ids, owner.ID)
		}
		return ids
	}
	s.Require().ElementsMatch([]string{"a-local", "u-local"}, ownerIDs(2))
	s.Require().ElementsMatch([]string{"b-local", "u-local"}, ownerIDs(3))
	h.WithRebalanceBarrier(func() {})
	s.Require().False(h.InterestView("orders").Active, "an immutable ownership decision cannot renew its own permit")
}

func (s *HubSuite) TestRoundRobinAdaptsToAddedConsumer() {
	strategy := NewRoundRobinStrategy()
	a := &ConsumerEntry{ID: "a", Topic: "orders", Group: "workers"}
	b := &ConsumerEntry{ID: "b", Topic: "orders", Group: "workers"}
	c := &ConsumerEntry{ID: "c", Topic: "orders", Group: "workers"}
	s.Require().Equal("a", strategy.Select([]*ConsumerEntry{a, b}, nil).ID)
	s.Require().Equal("b", strategy.Select([]*ConsumerEntry{a, b}, nil).ID)
	s.Require().Equal("c", strategy.Select([]*ConsumerEntry{a, b, c}, nil).ID)
}

func (s *HubSuite) TestGroupDeliveryRemainsInFlightUntilReplicatedDelete() {
	hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	hub.Register("c1", "orders", "workers", make(chan *pb.QueueMessage, 1))
	key := []byte("delivery-tag")
	s.Require().Equal([]string{"workers"}, hub.DispatchToTopic("orders", &pb.QueueMessage{Topic: "orders"}, key))
	s.Require().True(hub.HasInFlightForConsumer("c1", key))
	s.Require().False(hub.HasInFlightForConsumer("c1", []byte("other")))
	s.Require().Equal(1, hub.GroupInFlightCount())
	hub.RemoveDeletedBatch([][]byte{key})
	s.Require().Equal(0, hub.GroupInFlightCount())
}

func (s *HubSuite) TestStandaloneGroupReservesMessageAcrossMembersAndScans() {
	d, _ := newPipelineTest(&s.Suite)
	first, second := make(chan *pb.QueueMessage, 2), make(chan *pb.QueueMessage, 2)
	d.hub.Register("first", "orders", "workers", first)
	d.hub.Register("second", "orders", "workers", second)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
	s.Require().Equal(1, d.dispatchAll())
	msg := <-first
	s.Require().Equal(key, msg.DeliveryTag)
	s.Require().True(d.hub.BeginSend("first", msg))
	for range 5 {
		s.Require().Zero(d.dispatchAll(), "another group member must not receive an in-flight key")
	}
	// A membership epoch change must preserve the current local reservation.
	third := make(chan *pb.QueueMessage, 1)
	d.hub.Register("third", "orders", "workers", third)
	s.Require().Zero(d.dispatchAll())
	s.Require().Empty(first)
	s.Require().Empty(second)
	s.Require().Empty(third)
}

func (s *HubSuite) TestStandaloneGroupHoldsReservationUntilAckPersistence() {
	d, ledger := newPipelineTest(&s.Suite)
	first, second := make(chan *pb.QueueMessage, 2), make(chan *pb.QueueMessage, 2)
	other := make(chan *pb.QueueMessage, 2)
	d.hub.Register("first", "orders", "workers", first)
	d.hub.Register("second", "orders", "workers", second)
	d.hub.Register("other", "orders", "archive", other)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
	s.Require().Equal(1, d.dispatchAll())
	s.Require().True(d.hub.BeginSend("first", <-first))
	<-other
	s.Require().True(d.hub.MarkAcknowledgedSent("first", key))
	d.deleter.OnAcknowledged = d.hub.RemoveAcknowledgedBatch
	fail := true
	d.deleter.AcknowledgeBatch = func(acks []raft.DeliveryAck) error {
		if fail {
			return errors.New("temporary persistence failure")
		}
		return ledger.Acknowledge(acks)
	}
	s.Require().True(d.deleter.TryMarkAcknowledged(key, "g:workers"))
	s.Require().Zero(d.dispatchAll(), "an ACK waiting for a flush still reserves the group")
	d.deleter.flush()
	s.Require().Zero(d.dispatchAll(), "a failed ACK flush must retain the reservation")
	s.Require().Len(d.hub.groupInFlight, 2)
	fail = false
	d.deleter.flush()
	s.Require().Len(d.hub.groupInFlight, 1, "only the completed group releases its reservation")
	d.hub.ExpireInFlight(time.Now().Add(time.Minute))
	s.Require().Equal(1, d.dispatchAll(), "the other group still needs the shared payload")
	s.Require().Len(other, 1)
	s.Require().Empty(first)
	s.Require().Empty(second, "a durably completed group must not receive a retry")
}

func (s *HubSuite) TestStandaloneGroupReservationReleasePaths() {
	for _, path := range []string{"timeout", "nack", "disconnect", "rejected_queue", "delete", "remove", "ack"} {
		s.Run(path, func() {
			d, _ := newPipelineTest(&s.Suite)
			h := d.hub
			first, second := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
			h.Register("first", "orders", "workers", first)
			h.Register("second", "orders", "workers", second)
			key := []byte("key")
			s.Require().NotEmpty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
			msg := <-first
			if path == "nack" || path == "ack" {
				s.Require().True(h.BeginSend("first", msg))
			}
			for range 2 {
				switch path {
				case "timeout":
					h.ExpireInFlight(time.Now().Add(time.Minute))
				case "nack":
					h.AcknowledgeSent("first", key)
				case "disconnect":
					h.Unregister("first")
				case "rejected_queue":
					h.RejectQueuedAttempt("first", msg)
				case "delete":
					h.RemoveDeletedBatch([][]byte{key})
				case "remove":
					h.RemoveInFlightForConsumer("first", key)
				case "ack":
					h.RemoveAcknowledgedBatch([]raft.DeliveryAck{{Key: key, Recipient: "g:workers"}})
				}
			}
			s.Require().Empty(h.groupInFlight)
			// Direct Hub use has no durable manifest: verify that a released
			// reservation can be acquired by another member, exactly once.
			s.Require().NotEmpty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
			retry := <-second
			h.RejectQueuedAttempt("first", msg)
			s.Require().True(h.CanSend("second", retry), "a stale attempt cannot erase the new owner's reservation")
			s.Require().Empty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
			s.Require().Len(h.groupInFlight, 1)
		})
	}
}

func (s *HubSuite) TestStandaloneGroupReservationIsAtomic() {
	d, _ := newPipelineTest(&s.Suite)
	for _, id := range []string{"first", "second", "third"} {
		d.hub.Register(id, "orders", "workers", make(chan *pb.QueueMessage, 32))
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	var sent atomic.Int32
	for range 32 {
		workers.Go(func() {
			<-start
			sent.Add(int32(len(d.hub.DispatchToTopic("orders", &pb.QueueMessage{}, []byte("key")))))
		})
	}
	close(start)
	workers.Wait()
	s.Require().EqualValues(1, sent.Load(), "concurrent dispatches must share one group reservation")
	s.Require().Len(d.hub.groupInFlight, 1)
}

func (s *HubSuite) TestStandaloneReservationsKeepGroupsTopicsAndUniversalConsumersIndependent() {
	d, _ := newPipelineTest(&s.Suite)
	h := d.hub
	// The first two subscriptions also collide if topic and group are joined
	// with an unescaped delimiter rather than stored as separate fields.
	subscriptions := []struct{ id, topic, group string }{
		{"a", "orders|workers", "workers"},
		{"b", "orders", "workers|workers"},
		{"c", "orders", "workers"},
		{"d", "orders", "workers"},
		{"u", "orders", ""},
		{"v", "orders", ""},
	}
	for _, sub := range subscriptions {
		h.Register(sub.id, sub.topic, sub.group, make(chan *pb.QueueMessage, 2))
	}
	key := []byte("same-key")
	s.Require().Len(h.DispatchToTopic("orders|workers", &pb.QueueMessage{}, key), 1)
	s.Require().Len(h.DispatchToTopic("orders", &pb.QueueMessage{}, key), 4)
	s.Require().Empty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
	s.Require().Len(h.groupInFlight, 3)
}

func (s *HubSuite) TestStandaloneFullQueueDoesNotReserveGroup() {
	d, _ := newPipelineTest(&s.Suite)
	first, second := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
	first <- &pb.QueueMessage{}
	second <- &pb.QueueMessage{}
	d.hub.Register("first", "orders", "workers", first)
	d.hub.Register("second", "orders", "workers", second)
	s.Require().Empty(d.hub.DispatchToTopic("orders", &pb.QueueMessage{}, []byte("key")))
	s.Require().Empty(d.hub.groupInFlight)
	<-second
	s.Require().NotEmpty(d.hub.DispatchToTopic("orders", &pb.QueueMessage{}, []byte("key")))
	s.Require().Len(second, 1)
}

func (s *HubSuite) TestBeginSendGrantsFullAckWindowAfterQueueWait() {
	d, _ := newPipelineTest(&s.Suite)
	h := d.hub
	h.SetDeliveryTimeout(time.Minute)
	ch := make(chan *pb.QueueMessage, 1)
	h.Register("only", "orders", "workers", ch)
	key := []byte("key")
	s.Require().NotEmpty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
	msg := <-ch
	// Model an attempt that spent most of its queue lifetime waiting behind a
	// slow Send, without wall-clock sleeps in the regression test.
	h.inFlightMu.Lock()
	record := h.deliveryRecords["only"][string(key)]
	record.expires = time.Now().Add(10 * time.Second)
	queueDeadline := record.expires
	h.deliveryRecords["only"][string(key)] = record
	h.inFlightMu.Unlock()
	started := time.Now()
	s.Require().True(h.BeginSend("only", msg))
	s.Require().False(h.BeginSend("only", msg), "one attempt cannot repeatedly extend its ACK deadline")
	h.ExpireInFlight(queueDeadline.Add(time.Second))
	s.Require().True(h.HasInFlightForConsumer("only", key), "queue time must not shorten the sent attempt's ACK window")
	s.Require().Empty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
	h.inFlightMu.Lock()
	sendDeadline := h.deliveryRecords["only"][string(key)].expires
	h.inFlightMu.Unlock()
	s.Require().False(sendDeadline.Before(started.Add(time.Minute)))
	h.ExpireInFlight(sendDeadline.Add(time.Nanosecond))
	s.Require().Empty(h.groupInFlight, "sent attempts must still time out")
}

func (s *HubSuite) TestBeginSendRejectsExpiredReservationBeforeSweep() {
	d, _ := newPipelineTest(&s.Suite)
	h := d.hub
	ch := make(chan *pb.QueueMessage, 1)
	h.Register("only", "orders", "workers", ch)
	key := []byte("key")
	s.Require().NotEmpty(h.DispatchToTopic("orders", &pb.QueueMessage{}, key))
	msg := <-ch

	h.inFlightMu.Lock()
	record := h.deliveryRecords["only"][string(key)]
	record.expires = time.Now().Add(-time.Second)
	h.deliveryRecords["only"][string(key)] = record
	h.inFlightMu.Unlock()

	s.Require().False(h.BeginSend("only", msg))
	s.Require().True(h.HasInFlightForConsumer("only", key), "the sweep has not released the reservation")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runInFlightMaintenance(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	s.Require().Eventually(func() bool {
		return !h.HasInFlightForConsumer("only", key)
	}, time.Second, time.Millisecond)
}
