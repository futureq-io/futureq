package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/futureq-io/futureq/internal/config"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	"github.com/futureq-io/stormoar/v4/statemachine"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
)

type DeliveryLedgerSuite struct {
	suite.Suite
}

func TestDeliveryLedgerSuite(t *testing.T) {
	suite.Run(t, new(DeliveryLedgerSuite))
}

type ledgerCommitModeDB struct {
	storage.DB
	modes []storage.SyncMode
}

func (db *ledgerCommitModeDB) NewBatch() storage.Batch {
	return &ledgerCommitModeBatch{Batch: db.DB.NewBatch(), db: db}
}

type ledgerCommitModeBatch struct {
	storage.Batch
	db *ledgerCommitModeDB
}

func (b *ledgerCommitModeBatch) Commit(mode storage.SyncMode) error {
	b.db.modes = append(b.db.modes, mode)
	return b.Batch.Commit(mode)
}

func (s *DeliveryLedgerSuite) TestStandaloneLedgerSyncsPreparationOnly() {
	for _, engine := range []string{"pebble", "bolt"} {
		for _, preparation := range []string{"single", "batch"} {
			s.Run(engine+"/"+preparation, func() {
				d, ledger := newPreloadTest(&s.Suite, engine)
				d.hub.Register("a", "orders", "a", make(chan *pb.QueueMessage, 1))
				d.hub.Register("b", "orders", "b", make(chan *pb.QueueMessage, 1))
				key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
				observed := &ledgerCommitModeDB{DB: d.db}
				ledger.db = observed
				if preparation == "single" {
					state, err := ledger.Prepare("orders", key)
					s.Require().NoError(err)
					s.Require().NotNil(state)
				} else {
					view := d.hub.InterestView("orders")
					states, err := ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{{Key: key, Epoch: view.Epoch, Recipients: view.Recipients}})
					s.Require().NoError(err)
					s.Require().NotNil(states[string(key)])
				}
				s.Require().Equal([]storage.SyncMode{storage.Sync}, observed.modes, "preparation must sync before delivery")
				s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}))
				s.Require().Equal([]storage.SyncMode{storage.Sync, storage.NoSync}, observed.modes)
				state, err := raft.ReadDeliveryState(d.db, key)
				s.Require().NoError(err)
				s.Require().False(state.Needs("g:a"))
				s.Require().True(state.Needs("g:b"))
				s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:b"}}))
				s.Require().Equal([]storage.SyncMode{storage.Sync, storage.NoSync, storage.NoSync}, observed.modes, "final ACK deletion must also remain NoSync")
				_, _, err = d.db.Get(key)
				s.Require().ErrorIs(err, storage.ErrNotFound)
			})
		}
	}
}

func (s *DeliveryLedgerSuite) TestTypedAndWireDeliveryLedgerAgree() {
	for _, engine := range []string{"pebble", "bolt"} {
		s.Run(engine, func() {
			typedDB, typed := newPreloadTest(&s.Suite, engine)
			wireDB, wire := newPreloadTest(&s.Suite, engine)
			// Route through the real wire adapter for the comparison, including
			// command and result decoding, while keeping the backing stores independent.
			adapter := NewDeliveryLedger(wire.db, nil, nil, nil)
			wire.propose = adapter.apply
			epoch := uint64(1)
			recipients := []string{"g:a", "g:b", "u:old", "g:\xff\xfe", "g:<>&\u2028"}
			view := func(string) (uint64, []string, bool) { return epoch, recipients, true }
			typed.recipients, wire.recipients = view, view
			var typedDeleted, wireDeleted [][]byte
			typed.OnDelete = func(keys [][]byte) { typedDeleted = append(typedDeleted, keys...) }
			adapter.OnDelete = func(keys [][]byte) { wireDeleted = append(wireDeleted, keys...) }
			due := time.Now().Add(-time.Second).UnixMilli()
			a := putPipelineEvent(&s.Suite, typedDB, "orders", 1, due)
			b := putPipelineEvent(&s.Suite, typedDB, "orders", 2, due)
			empty := putPipelineEvent(&s.Suite, typedDB, "orders", 3, due)
			for id := uint64(1); id <= 3; id++ {
				putPipelineEvent(&s.Suite, wireDB, "orders", id, due)
			}
			missing := utils.EventKey(1, 2, 100)
			items := []raft.DeliveryPrepare{{Key: a, Epoch: epoch, Recipients: recipients}, {Key: b, Epoch: epoch, Recipients: recipients}, {Key: empty, Epoch: epoch}, {Key: missing, Epoch: epoch, Recipients: recipients}}
			compareBatch := func(items []raft.DeliveryPrepare) {
				s.T().Helper()
				left, err := typed.PrepareBatch(context.Background(), items)
				s.Require().NoError(err)
				right, err := wire.PrepareBatch(context.Background(), items)
				s.Require().NoError(err)
				s.Require().Equal(right, left)
			}
			compareStores := func() {
				s.T().Helper()
				left, right := map[string][]byte{}, map[string][]byte{}
				s.Require().NoError(typed.db.Scan(nil, func(k, v []byte) error { left[string(k)] = append([]byte(nil), v...); return nil }))
				s.Require().NoError(wire.db.Scan(nil, func(k, v []byte) error { right[string(k)] = append([]byte(nil), v...); return nil }))
				s.Require().Equal(right, left)
				s.Require().Equal(wireDeleted, typedDeleted)
			}
			compareAck := func(acks []raft.DeliveryAck) {
				s.T().Helper()
				s.Require().NoError(typed.Acknowledge(acks))
				s.Require().NoError(wire.Acknowledge(acks))
				compareStores()
			}
			compareBatch(items)
			compareStores()
			compareBatch(items) // all hits, plus absent and recipient-free payloads
			compareAck([]raft.DeliveryAck{{Key: a, Recipient: "g:a"}, {Key: a, Recipient: "g:a"}, {Key: b, Recipient: "g:\xff\xfe"}, {Key: missing, Recipient: "unknown"}})
			epoch++
			recipients = []string{"g:new"}
			for i := range items {
				items[i].Epoch = epoch
				items[i].Recipients = recipients
			}
			compareBatch(items)
			compareStores()
			left, err := typed.Prepare("orders", a)
			s.Require().NoError(err)
			right, err := wire.Prepare("orders", a)
			s.Require().NoError(err)
			s.Require().Equal(right, left)
			epoch++ // exercise the single-key miss/refresh path too
			left, err = typed.Prepare("orders", b)
			s.Require().NoError(err)
			right, err = wire.Prepare("orders", b)
			s.Require().NoError(err)
			s.Require().Equal(right, left)
			compareStores()
			compareAck([]raft.DeliveryAck{{Key: a, Recipient: "g:b"}, {Key: a, Recipient: "g:\xff\xfe"}, {Key: a, Recipient: "g:<>&\u2028"}})
			compareAck([]raft.DeliveryAck{{Key: b, Recipient: "g:a"}, {Key: b, Recipient: "g:b"}, {Key: b, Recipient: "g:<>&\u2028"}})
			compareBatch(items) // final ACK deletion cannot resurrect payloads
			compareStores()
		})
	}
}

func (s *DeliveryLedgerSuite) TestPrepareBatchValidatesManifestHitsWithoutEncoding() {
	d, ledger := newPipelineTest(&s.Suite)
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().UnixMilli())
	valid := raft.DeliveryPrepare{Key: key, Epoch: 1, Recipients: []string{"g:a"}}
	_, err := ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{valid})
	s.Require().NoError(err)
	ledger.ProposeContext = func(context.Context, []byte) (statemachine.Result, error) {
		s.Require().FailNow("manifest hits must not propose")
		return statemachine.Result{}, nil
	}
	for _, items := range [][]raft.DeliveryPrepare{
		nil, {valid, valid}, {{Key: key, Epoch: 1, Recipients: []string{"bad"}}}, {{Key: key, Epoch: 1, Recipients: []string{"g:" + strings.Repeat("<", raft.MaxDeliveryPrepareBytes)}}},
	} {
		_, err = ledger.PrepareBatch(context.Background(), items)
		s.Require().Error(err)
	}
	_, err = ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{valid})
	s.Require().NoError(err)
}

type ledgerWriteFailureDB struct {
	storage.DB
	fail error
}

func (db *ledgerWriteFailureDB) NewBatch() storage.Batch {
	return &ledgerWriteFailureBatch{Batch: db.DB.NewBatch(), db: db}
}

type ledgerWriteFailureBatch struct {
	storage.Batch
	db *ledgerWriteFailureDB
}

func (b *ledgerWriteFailureBatch) Set(k, v []byte) error {
	if strings.HasPrefix(string(k), "metadata/delivery/") && b.db.fail != nil {
		return b.db.fail
	}
	return b.Batch.Set(k, v)
}

func (s *DeliveryLedgerSuite) TestStandaloneReceiptFlushFailureDoesNotPublishState() {
	for _, engine := range []string{"pebble", "bolt"} {
		for _, single := range []bool{false, true} {
			s.Run(engine+"/single="+map[bool]string{true: "true", false: "false"}[single], func() {
				d, ledger := newPreloadTest(&s.Suite, engine)
				key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().UnixMilli())
				failure := errors.New("receipt write failed")
				observed := &ledgerWriteFailureDB{DB: d.db, fail: failure}
				ledger.db = observed
				ledger.recipients = func(string) (uint64, []string, bool) { return 1, []string{"g:a", "g:b"}, true }
				prepare := func() error {
					if single {
						state, err := ledger.Prepare("orders", key)
						if err != nil {
							s.Require().Nil(state)
						}
						return err
					}
					states, err := ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{{Key: key, Epoch: 1, Recipients: []string{"g:a", "g:b"}}})
					if err != nil {
						s.Require().Nil(states)
					}
					return err
				}
				s.Require().ErrorIs(prepare(), failure)
				state, err := raft.ReadDeliveryState(d.db, key)
				s.Require().NoError(err)
				s.Require().Nil(state)
				observed.fail = nil
				s.Require().NoError(prepare())
				observed.fail = failure
				s.Require().ErrorIs(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}), failure)
				state, err = raft.ReadDeliveryState(d.db, key)
				s.Require().NoError(err)
				s.Require().True(state.Needs("g:a"))
				observed.fail = nil
				s.Require().NoError(ledger.Acknowledge([]raft.DeliveryAck{{Key: key, Recipient: "g:a"}}))
				state, err = raft.ReadDeliveryState(d.db, key)
				s.Require().NoError(err)
				s.Require().False(state.Needs("g:a"))
				s.Require().True(state.Needs("g:b"))
			})
		}
	}
}

func (s *DeliveryLedgerSuite) TestPreparationSizingHonorsExactChunkBoundary() {
	for _, path := range []string{"scan", "preload", "maintenance"} {
		s.Run(path, func() {
			d, ledger := newPipelineTest(&s.Suite)
			d.hub.Register("local", "orders", "workers", nil)
			now := time.Now().UnixMilli()
			a := putPipelineEvent(&s.Suite, d, "orders", 1, now-1000)
			putPipelineEvent(&s.Suite, d, "orders", 2, now-1000)
			view := d.hub.InterestView("orders")
			item := raft.DeliveryPrepare{Key: a, Epoch: view.Epoch, Recipients: view.Recipients}
			if path == "maintenance" {
				item.Epoch = 0
				_, err := ledger.PrepareBatch(context.Background(), []raft.DeliveryPrepare{item})
				s.Require().NoError(err)
				item.Epoch = view.Epoch
			}
			data, err := raft.MarshalPrepareDeliveryBatchCmd([]raft.DeliveryPrepare{item})
			s.Require().NoError(err)
			d.Limits.Bytes = len(data)
			var chunk deliveryChunk
			switch path {
			case "scan":
				chunk = d.collectTopic("orders", now)
			case "preload":
				p := &topicPreload{epoch: view.Epoch, keys: map[[utils.EventKeySize]byte]bool{[utils.EventKeySize]byte(a): true}, items: candidateHeap{{key: [utils.EventKeySize]byte(a), due: now - 1000}}}
				d.preloadCount = 1
				chunk = d.collectPreloaded("orders", p, view, now)
			case "maintenance":
				chunk = d.collectMaintenance()
			}
			s.Require().Len(chunk.items, 1, "a command fitting exactly must be admitted")
			cmd, err := raft.MarshalPrepareDeliveryBatchCmd(chunk.items)
			s.Require().NoError(err)
			s.Require().Len(cmd, d.Limits.Bytes)
		})
	}
}

func (s *DeliveryLedgerSuite) TestStandaloneRecipientAckFailureRetainsPayloadAndRetries() {
	db, err := storage.NewPebble(config.Pebble{Mode: "memory"}, zap.NewNop())
	s.Require().NoError(err)
	defer db.Close() //nolint:errcheck
	hub := NewHub(NewRoundRobinStrategy(), zap.NewNop(), make(chan struct{}, 1))
	a := make(chan *pb.QueueMessage, 1)
	b := make(chan *pb.QueueMessage, 1)
	hub.Register("a", "orders", "a", a)
	hub.Register("b", "orders", "b", b)
	ledger := NewDeliveryLedger(db, hub.LocalDeliveryRecipients, NewDirectDeleteBackend(db, zap.NewNop()), nil)
	deleter := NewDeleter(ledger, time.Hour, zap.NewNop())
	fail := true
	deleter.AcknowledgeBatch = func(acks []raft.DeliveryAck) error {
		if fail {
			fail = false
			return errors.New("temporary failure")
		}
		return ledger.Acknowledge(acks)
	}
	key := utils.EventKey(1, utils.TopicHash("orders"), 1)
	batch := db.NewBatch()
	s.Require().NoError(batch.Set(key, []byte("payload")))
	s.Require().NoError(batch.Commit(storage.Sync))
	s.Require().NoError(batch.Close())
	manifest, err := ledger.Prepare("orders", key)
	s.Require().NoError(err)
	s.Require().Len(hub.DispatchPrepared("orders", &pb.QueueMessage{}, key, manifest), 2)
	<-a
	<-b
	s.Require().True(hub.RemoveInFlightForConsumer("a", key))
	deleter.MarkAcknowledged(key, "g:a")
	deleter.flush()
	s.Require().Len(deleter.acks, 1)
	deleter.flush()
	s.Require().Empty(deleter.acks)
	manifest, err = ledger.Prepare("orders", key)
	s.Require().NoError(err)
	s.Require().False(manifest.Needs("g:a"))
	s.Require().True(manifest.Needs("g:b"))
	hub.ExpireInFlight(time.Now().Add(time.Minute))
	s.Require().Equal([]string{"b"}, hub.DispatchPrepared("orders", &pb.QueueMessage{}, key, manifest))
	s.Require().Empty(a, "an ACKed group is skipped even after local in-flight timeout")
	<-b
	s.Require().True(hub.RemoveInFlightForConsumer("b", key))
	deleter.MarkAcknowledged(key, "g:b")
	deleter.flush()
	_, _, err = db.Get(key)
	s.Require().ErrorIs(err, storage.ErrNotFound)
}

func (s *DeliveryLedgerSuite) TestPersistedAckReleasesOnlyCompletedRecipients() {
	d, ledger := newPipelineTest(&s.Suite)
	hub := d.hub
	groups := map[string]string{"a": "a", "b": "b", "u": "", "v": ""}
	queues := make(map[string]chan *pb.QueueMessage)
	for id, group := range groups {
		queues[id] = make(chan *pb.QueueMessage, 1)
		hub.Register(id, "orders", group, queues[id])
	}
	key := putPipelineEvent(&s.Suite, d, "orders", 1, time.Now().Add(-time.Second).UnixMilli())
	s.Require().Equal(1, d.dispatchAll())
	for id, queue := range queues {
		s.Require().True(hub.BeginSend(id, <-queue))
	}
	d.deleter.AcknowledgeBatch = ledger.Acknowledge
	d.deleter.OnAcknowledged = hub.RemoveAcknowledgedBatch
	for _, ack := range []raft.DeliveryAck{{Key: key, Recipient: "g:a"}, {Key: key, Recipient: "u:u"}} {
		id := "a"
		if ack.Recipient == "u:u" {
			id = "u"
		}
		s.Require().True(hub.MarkAcknowledgedSent(id, key))
		s.Require().True(d.deleter.TryMarkAcknowledged(key, ack.Recipient))
		s.Require().True(hub.HasInFlightForConsumer(id, key), "retain tracking before commit")
	}
	d.deleter.flush()
	s.Require().False(hub.HasInFlightForConsumer("a", key))
	s.Require().False(hub.HasInFlightForConsumer("u", key))
	s.Require().True(hub.HasInFlightForConsumer("b", key), "another group's delivery is still pending")
	s.Require().True(hub.HasInFlightForConsumer("v", key), "another universal recipient is still pending")
	manifest, err := raft.ReadDeliveryState(d.db, key)
	s.Require().NoError(err)
	s.Require().False(manifest.Needs("g:a"))
	s.Require().False(manifest.Needs("u:u"))
	s.Require().True(manifest.Needs("g:b"))
	s.Require().True(manifest.Needs("u:v"))
	_, closer, err := d.db.Get(key)
	s.Require().NoError(err, "shared payload is retained for incomplete recipients")
	s.Require().NoError(closer.Close())
	s.Require().Zero(d.dispatchAll(), "committed recipients must not be redelivered")
}

// Inject at the storage commit boundary, after the ledger has built its real
// ACK/delete batch. Successful attempts still commit to the underlying DB.
type standaloneAckCommitDB struct {
	storage.DB
	beforeCommit func(storage.SyncMode) error
}

func (db *standaloneAckCommitDB) NewBatch() storage.Batch {
	return &standaloneAckCommitBatch{Batch: db.DB.NewBatch(), beforeCommit: db.beforeCommit}
}

type standaloneAckCommitBatch struct {
	storage.Batch
	beforeCommit func(storage.SyncMode) error
}

func (b *standaloneAckCommitBatch) Commit(mode storage.SyncMode) error {
	if err := b.beforeCommit(mode); err != nil {
		return err
	}
	return b.Batch.Commit(mode)
}

func (s *DeliveryLedgerSuite) TestStandaloneFinalAckCommitsBeforeDeletingTracking() {
	d, ledger := newPipelineTest(&s.Suite)
	h := d.hub
	topic := s.T().Name()
	h.SetDeliveryTimeout(time.Minute)
	first, second := make(chan *pb.QueueMessage, 1), make(chan *pb.QueueMessage, 1)
	h.Register("first", topic, "workers", first)
	h.Register("second", topic, "workers", second)
	s.T().Cleanup(func() { h.Unregister("first"); h.Unregister("second") })
	key := putPipelineEvent(&s.Suite, d, topic, 1, time.Now().Add(-time.Second).UnixMilli())
	s.Require().Equal(1, d.dispatchAll())
	s.Require().True(h.BeginSend("first", <-first))
	s.Require().True(h.MarkAcknowledgedSent("first", key))

	assertStored := func(present bool) {
		s.T().Helper()
		for _, storedKey := range [][]byte{key, raft.DeliveryStateKey(key)} {
			_, closer, err := d.db.Get(storedKey)
			if present {
				s.Require().NoError(err)
				s.Require().NoError(closer.Close())
			} else {
				s.Require().ErrorIs(err, storage.ErrNotFound)
			}
		}
	}
	assertTracked := func() {
		s.T().Helper()
		s.Require().True(h.HasInFlightForConsumer("first", key))
		s.Require().Len(h.groupInFlight, 1)
	}
	assertCleared := func() {
		s.T().Helper()
		s.Require().False(h.HasInFlightForConsumer("first", key))
		s.Require().Empty(h.deliveryRecords["first"])
		s.Require().Empty(h.groupInFlight)
	}
	var callbacks []string
	// Match startRun's production wiring, with observations around the calls.
	ledger.OnDelete = func(keys [][]byte) {
		s.Require().Equal([]string{"commit"}, callbacks)
		s.Require().Equal([][]byte{key}, keys)
		assertStored(false) // Both deletes must be visible before this callback.
		assertTracked()
		d.RemoveInFlightBatch(keys)
		h.RemoveDeletedBatch(keys)
		assertCleared()
		callbacks = append(callbacks, "delete")
	}
	d.deleter.AcknowledgeBatch = ledger.Acknowledge
	d.deleter.OnAcknowledged = func(acks []raft.DeliveryAck) {
		s.Require().Equal([]string{"commit", "delete"}, callbacks)
		s.Require().Equal([]raft.DeliveryAck{{Key: key, Recipient: "g:workers"}}, acks)
		assertStored(false)
		assertCleared()
		h.RemoveAcknowledgedBatch(acks)
		assertCleared() // The second cleanup must not decrement the gauge again.
		callbacks = append(callbacks, "acknowledged")
	}
	d.deleter.OnDelete = func(key []byte) {
		d.RemoveInFlight(key)
		h.RemoveDeletedBatch([][]byte{key})
	}
	commitAttempts := 0
	ledger.db = &standaloneAckCommitDB{DB: d.db, beforeCommit: func(mode storage.SyncMode) error {
		commitAttempts++
		s.Require().Equal(storage.NoSync, mode)
		assertStored(true)
		assertTracked()
		if commitAttempts == 1 {
			return errors.New("injected storage batch commit failure")
		}
		callbacks = append(callbacks, "commit")
		return nil
	}}
	s.Require().True(d.deleter.TryMarkAcknowledged(key, "g:workers"))
	d.deleter.flush()
	s.Require().Equal(1, commitAttempts)
	s.Require().Empty(callbacks, "failed storage commits must not run completion callbacks")
	assertStored(true)
	assertTracked()
	state, err := raft.ReadDeliveryState(d.db, key)
	s.Require().NoError(err)
	s.Require().True(state.Needs("g:workers"), "the failed final ACK must not persist a completion")
	s.Require().Len(d.deleter.acks, 1, "the final ACK must remain queued for retry")
	s.Require().Zero(d.dispatchAll(), "the second member cannot acquire the reserved message")
	s.Require().Empty(second)

	d.deleter.flush()
	s.Require().Equal(2, commitAttempts)
	s.Require().Equal([]string{"commit", "delete", "acknowledged"}, callbacks)
	assertStored(false)
	assertCleared()
	s.Require().Empty(d.deleter.acks)
	s.Require().Empty(d.deleter.ackKeys)
	d.deleter.flush()
	s.Require().Equal(2, commitAttempts, "completed ACKs must not commit again")
	s.Require().Zero(d.dispatchAll())
	s.Require().Empty(second)
	assertCleared()
}
