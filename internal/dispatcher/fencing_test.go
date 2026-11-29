package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	pb "github.com/futureq-io/protocol/proto/go"
	"github.com/futureq-io/stormoar/v4/statemachine"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
)

type FencingSuite struct {
	suite.Suite
}

func TestFencingSuite(t *testing.T) {
	suite.Run(t, new(FencingSuite))
}

func (s *FencingSuite) TestDeliveryPermitRejectsExpiredReadsAndOldQueuedAttempts() {
	hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	epoch, active := uint64(1), true
	hub.SetDeliveryFence(func() (uint64, bool) { return epoch, active }, time.Second)
	ch := make(chan *pb.QueueMessage, 4)
	hub.Register("consumer", "orders", "workers", ch)
	key := []byte("key")
	msg := &pb.QueueMessage{Topic: "orders", DeliveryTag: key}
	hub.GrantDeliveryPermit(epoch, time.Now().Add(-2*ConsumerReadPermit))
	s.Require().Empty(hub.DispatchToTopic("orders", msg, key), "delayed quorum responses cannot renew old permits")
	hub.GrantDeliveryPermit(epoch, time.Now())
	s.Require().NotEmpty(hub.DispatchToTopic("orders", msg, key))
	old := <-ch
	s.Require().True(hub.CanSend("consumer", old))
	hub.WithRebalanceBarrier(func() { epoch++; active = false })
	s.Require().False(hub.CanSend("consumer", old))
	s.Require().Empty(hub.DispatchToTopic("orders", msg, key))
	hub.ExpireInFlight(time.Now().Add(2 * time.Second))
	s.Require().Zero(hub.GroupInFlightCount())
	active = true
	hub.GrantDeliveryPermit(epoch, time.Now())
	s.Require().NotEmpty(hub.DispatchToTopic("orders", msg, key))
	current := <-ch
	s.Require().False(hub.CanSend("consumer", old), "an old buffered attempt cannot impersonate a retry of the same key")
	s.Require().True(hub.CanSend("consumer", current))
}

func (s *FencingSuite) TestConsumerBarrierReadsConcurrentlyAndRequiresBothQuorums() {
	const noFailure = ^uint64(0)
	for _, failingShard := range []uint64{noFailure, metadata.MetadataShardID, 99} {
		s.Run(fmt.Sprint(failingShard), func() {
			h := NewHub(NewRoundRobinStrategy(), zap.NewNop(), nil)
			version := func() (uint64, bool) { return 1, true }
			h.SetDeliveryFence(version, time.Second)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			entered := make(chan uint64, 2)
			release := make(chan struct{})
			barrier := newConsumerReadBarrier(ctx, func(ctx context.Context, shard uint64) error {
				entered <- shard
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if shard == failingShard {
					return errors.New("no quorum")
				}
				return nil
			}, version, h, 99)
			done := make(chan error, 1)
			go func() { done <- barrier() }()
			for range 2 {
				select {
				case <-entered:
				case <-time.After(time.Second):
					s.Require().FailNow("shard reads were serialized")
				}
			}
			s.Require().False(h.DeliveryPermitted())
			close(release)
			if failingShard == noFailure {
				s.Require().NoError(<-done)
				s.Require().True(h.DeliveryPermitted())
			} else {
				s.Require().Error(<-done)
				s.Require().False(h.DeliveryPermitted())
			}
		})
	}
}

func (s *FencingSuite) TestPreparedPublishedJobWaitsForSharedRenewalAndRechecksAck() {
	for _, ackWhileWaiting := range []bool{false, true} {
		s.Run(map[bool]string{false: "deliver", true: "already-acked"}[ackWhileWaiting], func() {
			d, ledger := newPipelineTest(&s.Suite)
			d.Limits.Workers = 1
			version := func() (uint64, bool) { return 1, true }
			d.hub.SetDeliveryFence(version, time.Second)
			ch := make(chan *pb.QueueMessage, 2)
			d.hub.Register("a", "orders", "a", ch)
			key := putPublishedEvent(&s.Suite, d, 1, time.Now().Add(-time.Second).UnixMilli(), []string{"g:a"})
			ctx, cancel := context.WithCancel(context.Background())
			var barriers, preparations atomic.Int32
			renewing := make(chan struct{})
			release := make(chan struct{})
			d.ReadBarrier = func() error {
				n := barriers.Add(1)
				if n > 1 {
					if n == 2 {
						close(renewing)
					}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				d.hub.GrantDeliveryPermit(1, time.Now())
				return nil
			}
			d.PrepareBatch = func(ctx context.Context, items []raft.DeliveryPrepare) (map[string]*raft.DeliveryState, error) {
				states, err := ledger.PublishedBatch(ctx, items)
				if preparations.Add(1) == 1 {
					// Invalidate the permit during validation, as a rebalance or
					// slow local read can do, without changing the assignment.
					d.hub.WithRebalanceBarrier(func() {})
				}
				return states, err
			}
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			s.T().Cleanup(func() { cancel(); <-done })
			select {
			case <-renewing:
			case <-time.After(time.Second):
				s.Require().FailNow("renewal did not start")
			}
			// Neither the delivery worker nor repeated scheduler ticks may
			// start another read while the shared refresh is blocked.
			s.Require().Never(func() bool { return barriers.Load() > 2 || len(ch) > 0 }, 30*time.Millisecond, time.Millisecond)
			if ackWhileWaiting {
				s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}))
			}
			close(release)
			if ackWhileWaiting {
				s.Require().Never(func() bool { return len(ch) > 0 }, 40*time.Millisecond, time.Millisecond)
			} else {
				select {
				case msg := <-ch:
					s.Require().Equal(key, msg.DeliveryTag)
				case <-time.After(time.Second):
					s.Require().FailNow("prepared batch did not resume")
				}
				s.Require().EqualValues(1, preparations.Load(), "resume must retain validated work")
			}
		})
	}
}

func (s *FencingSuite) TestPublishBoundAuthorizationDoesNotReadWhenPermitExpired() {
	d, _ := newPipelineTest(&s.Suite)
	d.hub.SetDeliveryFence(func() (uint64, bool) { return 1, true }, time.Second)
	d.ReadBarrier = func() error { s.Require().FailNow("delivery worker performed a quorum read"); return nil }
	s.Require().False(d.authorizePrepared(context.Background(), map[string]*raft.DeliveryState{"key": {PublishBound: true}}))
}

func (s *FencingSuite) TestMetadataNoOpsPreservePermitAndChangesStillFence() {
	sm := metadata.NewMetadataStateMachineFactory(zap.NewNop())(metadata.MetadataShardID, 1).(*metadata.MetadataStateMachine)
	h := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	h.SetDeliveryFence(sm.ConsumerVersion, time.Minute)
	sm.SetConsumerBarrier(h.WithConsumerBarrier)
	apply := func(kind metadata.CommandType, value any) statemachine.Result {
		data, err := json.Marshal(value)
		s.Require().NoError(err)
		result, err := sm.Update(statemachine.Entry{Cmd: append([]byte{byte(kind)}, data...)})
		s.Require().NoError(err)
		return result
	}
	add := map[string]any{"operation": "add", "topic": "orders", "group": "workers", "member": map[string]any{"id": "a", "node_id": 1}, "required": []uint64{1}}
	apply(metadata.ConsumerChangeCmd, add)
	epoch, active := sm.ConsumerVersion()
	s.Require().False(active)
	apply(metadata.ConsumerAckCmd, map[string]any{"epoch": epoch, "node_id": 1})
	h.GrantDeliveryPermit(epoch, time.Now())
	s.Require().True(h.DeliveryPermitted())
	for _, c := range []struct {
		kind  metadata.CommandType
		value any
	}{
		{metadata.ConsumerChangeCmd, add},
		{metadata.ConsumerChangeCmd, map[string]any{"operation": "remove", "topic": "orders", "group": "workers", "member": map[string]any{"id": "missing"}, "required": []uint64{1}}},
		{metadata.ConsumerChangeCmd, map[string]any{"operation": "reconcile", "node_id": 1, "local_ids": []string{"a"}, "required": []uint64{1}}},
		{metadata.ConsumerProbeCmd, map[string]any{"epoch": epoch - 1, "node_id": 1}},
		{metadata.ConsumerFenceCmd, map[string]any{"epoch": epoch, "node_id": 1}},
	} {
		apply(c.kind, c.value)
		s.Require().True(h.DeliveryPermitted(), "no-op %v must preserve the permit", c.kind)
	}
	// Address/leader-only topology updates leave consumer ownership unchanged.
	topo, err := metadata.MarshalUpdateTopologyCmd(&metadata.ShardTopology{ShardID: 42, LeaderID: 1, Nodes: map[uint64]string{1: "raft-1"}})
	s.Require().NoError(err)
	_, err = sm.Update(statemachine.Entry{Cmd: topo})
	s.Require().NoError(err)
	s.Require().True(h.DeliveryPermitted(), "unchanged consumer topology must preserve the permit")
	// Snapshot replacement always fences even if the restored epoch is identical.
	var snapshot bytes.Buffer
	s.Require().NoError(sm.SaveSnapshot(&snapshot, nil, nil))
	s.Require().NoError(sm.RecoverFromSnapshot(&snapshot, nil, nil))
	s.Require().False(h.DeliveryPermitted())
	h.GrantDeliveryPermit(epoch, time.Now())
	s.Require().True(h.DeliveryPermitted())
	apply(metadata.ConsumerProbeCmd, map[string]any{"epoch": epoch, "node_id": 1})
	s.Require().False(h.DeliveryPermitted(), "a real ownership transition still fences immediately")
	nextEpoch, active := sm.ConsumerVersion()
	s.Require().Equal(epoch+1, nextEpoch)
	s.Require().False(active)
	// Activation cannot resurrect the old permit.
	apply(metadata.ConsumerAckCmd, map[string]any{"epoch": nextEpoch, "node_id": 1})
	s.Require().False(h.DeliveryPermitted())
	h.GrantDeliveryPermit(nextEpoch, time.Now())
	s.Require().True(h.DeliveryPermitted())
	apply(metadata.ConsumerChangeCmd, map[string]any{"operation": "remove", "topic": "orders", "group": "workers", "member": map[string]any{"id": "a"}, "required": []uint64{1}})
	s.Require().False(h.DeliveryPermitted(), "an actual membership removal still revokes permission")
}

func (s *FencingSuite) TestPreparationExpiryRenewsButPendingEpochAndMinorityReject() {
	for _, fault := range []string{"expired", "pending", "minority"} {
		s.Run(fault, func() {
			d, ledger := newPipelineTest(&s.Suite)
			epoch, active := uint64(1), true
			d.hub.SetDeliveryFence(func() (uint64, bool) { return epoch, active }, time.Second)
			ch := make(chan *pb.QueueMessage, 1)
			d.hub.Register("local", "orders", "workers", ch)
			putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
			barriers := 0
			d.ReadBarrier = func() error {
				barriers++
				if fault == "minority" && barriers > 1 {
					return errors.New("no quorum")
				}
				d.hub.GrantDeliveryPermit(epoch, time.Now())
				return nil
			}
			d.PrepareBatch = func(ctx context.Context, items []raft.DeliveryPrepare) (map[string]*raft.DeliveryState, error) {
				d.hub.GrantDeliveryPermit(epoch, time.Now().Add(-2*ConsumerReadPermit))
				if fault == "pending" {
					d.hub.WithRebalanceBarrier(func() { epoch++; active = false })
				}
				return ledger.PrepareBatch(ctx, items)
			}
			if fault == "expired" {
				s.Require().Equal(1, d.dispatchAll())
				s.Require().Len(ch, 1)
			} else {
				s.Require().Zero(d.dispatchAll())
				s.Require().Empty(ch)
			}
			s.Require().Equal(2, barriers, "preparation is followed by a fresh quorum/epoch check")
		})
	}
}

func (s *FencingSuite) TestReviewRenewalAllowsLongPreparationBudget() {
	d, _ := newPipelineTest(&s.Suite)
	d.Limits.ValidationTimeout = time.Second
	d.hub.SetDeliveryFence(func() (uint64, bool) { return 1, true }, time.Second)
	ch := make(chan *pb.QueueMessage, 1)
	d.hub.Register("local", "orders", "workers", ch)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
	d.ReadBarrier = func() error {
		d.hub.GrantDeliveryPermit(1, time.Now())
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	s.T().Cleanup(func() { cancel(); <-done })
	select {
	case msg := <-ch:
		s.Require().Equal(key, msg.DeliveryTag)
		s.Require().True(d.hub.BeginSend("local", msg))
	case <-time.After(500 * time.Millisecond):
		s.Require().FailNow("successful permit renewals never admitted delivery")
	}
}

func (s *FencingSuite) TestReviewOlderBarrierCannotShortenPermit() {
	d, _ := newPipelineTest(&s.Suite)
	epoch := uint64(1)
	d.hub.SetDeliveryFence(func() (uint64, bool) { return epoch, true }, time.Second)
	ch := make(chan *pb.QueueMessage, 1)
	d.hub.Register("local", "orders", "workers", ch)
	newer := time.Now()
	d.hub.GrantDeliveryPermit(epoch, newer)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, newer.Add(-time.Second).UnixMilli())
	s.Require().Equal(1, d.dispatchAll())
	msg := <-ch
	d.hub.GrantDeliveryPermit(epoch, newer.Add(-2*ConsumerReadPermit))
	s.Require().Equal(newer.Add(ConsumerReadPermit), d.hub.permitUntil)
	s.Require().True(d.hub.BeginSend("local", msg), "an older read must not revoke a newer quorum grant")
	s.Require().Equal(key, msg.DeliveryTag)
	// A new epoch must not inherit the old epoch's deadline.
	epoch++
	older := newer.Add(-ConsumerReadPermit / 2)
	d.hub.GrantDeliveryPermit(epoch, older)
	s.Require().Equal(older.Add(ConsumerReadPermit), d.hub.permitUntil)
	// Expiry is still measured from read start, not completion.
	epoch++
	d.hub.GrantDeliveryPermit(epoch, newer.Add(-2*ConsumerReadPermit))
	s.Require().False(d.hub.DeliveryPermitted())
}
