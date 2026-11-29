package dispatcher

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futureq-io/futureq/internal/config"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	"github.com/futureq-io/stormoar/v4/statemachine"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
)

type DeleterSuite struct {
	suite.Suite
}

func TestDeleterSuite(t *testing.T) {
	suite.Run(t, new(DeleterSuite))
}

// ─── DirectDeleteBackend ─────────────────────────────────────────────────────

func (s *DeleterSuite) TestDirectDeleteBackend_RemovesKeys() {
	require := s.Require()

	db, err := storage.NewPebble(config.Pebble{Mode: "memory"}, zap.NewNop())
	require.NoError(err)
	defer db.Close()

	// Seed a key.
	b := db.NewBatch()
	require.NoError(b.Set([]byte("to-delete"), []byte("v")))
	require.NoError(b.Commit(storage.Sync))
	require.NoError(b.Close())

	before, closer, err := db.Get([]byte("to-delete"))
	require.NoError(err)
	require.Equal([]byte("v"), before)
	closer.Close()

	backend := NewDirectDeleteBackend(db, zap.NewNop())
	require.NoError(backend.DeleteKeys([][]byte{[]byte("to-delete")}))

	_, _, err = db.Get([]byte("to-delete"))
	require.Error(err, "expected key to be deleted")
}

func (s *DeleterSuite) TestDirectDeleteBackend_MultipleKeys() {
	require := s.Require()

	db, err := storage.NewPebble(config.Pebble{Mode: "memory"}, zap.NewNop())
	require.NoError(err)
	defer db.Close()

	b := db.NewBatch()
	for _, k := range []string{"k1", "k2", "k3"} {
		require.NoError(b.Set([]byte(k), []byte("v")))
	}
	require.NoError(b.Commit(storage.Sync))
	require.NoError(b.Close())

	backend := NewDirectDeleteBackend(db, zap.NewNop())
	require.NoError(backend.DeleteKeys([][]byte{
		[]byte("k1"), []byte("k2"), []byte("k3"),
	}))

	for _, k := range []string{"k1", "k2", "k3"} {
		_, _, err := db.Get([]byte(k))
		require.Error(err)
	}
}

func (s *DeleterSuite) TestDirectDeleteBackend_EmptyList_Succeeds() {
	require := s.Require()

	db, err := storage.NewPebble(config.Pebble{Mode: "memory"}, zap.NewNop())
	require.NoError(err)
	defer db.Close()

	backend := NewDirectDeleteBackend(db, zap.NewNop())
	require.NoError(backend.DeleteKeys([][]byte{}))
}

// ─── RaftDeleteBackend ──────────────────────────────────────────────────────

func (s *DeleterSuite) TestRaftDeleteBackend_ProposalsMarshalledCommand() {
	require := s.Require()

	var captured []byte
	proposeFn := func(cmd []byte) error {
		captured = append([]byte(nil), cmd...)
		return nil
	}

	backend := NewRaftDeleteBackend(proposeFn, zap.NewNop())

	key := make([]byte, utils.EventKeySize) // required key length for MarshalDeleteBatchCmd
	require.NoError(backend.DeleteKeys([][]byte{key}))

	require.NotNil(captured, "propose must be called")
	require.Equal(byte(1), captured[0], "first byte should be DeleteBatchCmd type (1)")
}

func (s *DeleterSuite) TestRaftDeleteBackend_ProposalsErrorPropagates() {
	require := s.Require()

	sentinel := errors.New("propose failed")
	proposeFn := func(cmd []byte) error { return sentinel }

	backend := NewRaftDeleteBackend(proposeFn, zap.NewNop())
	key := make([]byte, utils.EventKeySize)

	err := backend.DeleteKeys([][]byte{key})
	require.Error(err)
	require.Contains(err.Error(), sentinel.Error())
}

func (s *DeleterSuite) TestRaftDeleteBackend_InvalidKeyLength_Fails() {
	require := s.Require()

	proposeFn := func(cmd []byte) error { return nil }
	backend := NewRaftDeleteBackend(proposeFn, zap.NewNop())

	err := backend.DeleteKeys([][]byte{[]byte("short-key")})
	require.Error(err, "a non-25-byte key must be rejected")
}

// ─── Deleter ─────────────────────────────────────────────────────────────────

// mockBackend records every DeleteKeys call and can be set to fail.
type mockBackend struct {
	calls atomic.Int32
	err   error
	keys  [][]byte
}

func (m *mockBackend) DeleteKeys(keys [][]byte) error {
	m.calls.Add(1)
	m.keys = keys
	return m.err
}

func (s *DeleterSuite) TestDeleter_MarkDeleted_AccumulatesKeys() {
	require := s.Require()

	backend := &mockBackend{}
	d := NewDeleter(backend, time.Hour, zap.NewNop())

	d.MarkDeleted([]byte("a"))
	d.MarkDeleted([]byte("b"))

	d.mu.Lock()
	defer d.mu.Unlock()
	require.Len(d.pending, 2)
}

func (s *DeleterSuite) TestDeleter_Run_FlushesOnInterval() {
	require := s.Require()

	backend := &mockBackend{}
	d := NewDeleter(backend, 10*time.Millisecond, zap.NewNop())

	d.MarkDeleted([]byte("x"))
	d.MarkDeleted([]byte("y"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()

	// Wait for at least one flush.
	require.Eventually(func() bool {
		return backend.calls.Load() >= 1
	}, time.Second, 5*time.Millisecond)

	cancel()
	<-done
}

func (s *DeleterSuite) TestDeleter_RetriesFailedFlush() {
	require := s.Require()

	backend := &mockBackend{err: errors.New("boom")}
	d := NewDeleter(backend, time.Hour, zap.NewNop()) // long interval — only ctx cancel triggers flush

	d.MarkDeleted([]byte("retry-me"))

	// Trigger a flush manually via Run + Cancel.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	cancel()
	<-done

	// After a failed flush the key must be re-enqueued for retry.
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Len(d.pending, 1, "failed keys must be re-enqueued")
	require.Equal([]byte("retry-me"), d.pending[0])
}

func (s *DeleterSuite) TestDeleter_OnDelete_CalledForEachKey() {
	require := s.Require()

	backend := &mockBackend{}
	d := NewDeleter(backend, time.Hour, zap.NewNop())

	var deleted []string
	d.OnDelete = func(key []byte) { deleted = append(deleted, string(key)) }

	d.MarkDeleted([]byte("k1"))
	d.MarkDeleted([]byte("k2"))

	// Trigger flush via ctx cancel.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	cancel()
	<-done

	require.Len(deleted, 2)
	require.Contains(deleted, "k1")
	require.Contains(deleted, "k2")
}

func (s *DeleterSuite) TestDeleter_MarkDeleted_CopiesKey() {
	require := s.Require()

	backend := &mockBackend{}
	d := NewDeleter(backend, time.Hour, zap.NewNop())

	original := []byte("original-key")
	d.MarkDeleted(original)

	// Mutating the original slice must not affect the pending copy.
	original[0] = 'X'

	d.mu.Lock()
	defer d.mu.Unlock()
	require.Equal([]byte("original-key"), d.pending[0])
}

// Exercise the production ledger/backend path: a blocked Raft proposal must
// neither serialize independent batches nor release their tracking prematurely.
func (s *DeleterSuite) TestConcurrentDeletionFlushes() {
	for _, kind := range []string{"ack", "delete"} {
		s.Run(kind, func() {
			type proposal struct {
				cmd  []byte
				done chan error
			}
			started := make(chan proposal, 8)
			release := make(chan struct{})
			propose := func(cmd []byte) (statemachine.Result, error) {
				p := proposal{cmd: cmd, done: make(chan error, 1)}
				started <- p
				select {
				case err := <-p.done:
					return statemachine.Result{}, err
				case <-release:
					return statemachine.Result{}, errors.New("test stopping")
				}
			}
			backend := NewRaftDeleteBackend(func(cmd []byte) error {
				_, err := propose(cmd)
				return err
			}, zap.NewNop())
			ledger := NewDeliveryLedger(nil, nil, backend, propose)
			d := NewDeleter(ledger, time.Millisecond, zap.NewNop())
			d.MaxConcurrentFlushes = 2
			d.AcknowledgeBatch = ledger.Acknowledge
			completed := make(chan byte, 8)
			d.OnAcknowledged = func(acks []raft.DeliveryAck) {
				for _, ack := range acks {
					completed <- ack.Key[utils.EventKeySize-1]
				}
			}
			d.OnDelete = func(key []byte) { completed <- key[utils.EventKeySize-1] }
			enqueue := func(id byte) {
				key := make([]byte, utils.EventKeySize)
				key[utils.EventKeySize-1] = id
				if kind == "ack" {
					s.Require().True(d.TryMarkAcknowledged(key, "g:a"))
				} else {
					s.Require().True(d.TryMarkDeleted(key))
				}
			}
			next := func() proposal {
				select {
				case p := <-started:
					return p
				case <-time.After(time.Second):
					s.Require().FailNow("independent batch did not reach Raft")
					return proposal{}
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			assert := s.Assert()
			s.T().Cleanup(func() {
				cancel()
				close(release)
				select {
				case <-done:
				case <-time.After(time.Second):
					assert.Fail("deleter did not stop")
				}
			})

			enqueue(1)
			first := next()
			enqueue(2)
			second := next() // First proposal is still blocked.
			enqueue(3)
			select {
			case <-started:
				s.Require().FailNow("exceeded configured concurrency")
			case <-time.After(20 * time.Millisecond):
			}
			s.Require().Empty(completed, "submission must not release tracking")
			d.mu.Lock()
			tracked := len(d.ackKeys) + len(d.deleteKeys)
			d.mu.Unlock()
			s.Require().Equal(3, tracked, "queued and in-progress work remain tracked")

			first.done <- nil
			select {
			case id := <-completed:
				s.Require().Equal(byte(1), id)
			case <-time.After(time.Second):
				s.Require().FailNow("successful batch did not release tracking")
			}
			third := next()
			second.done <- errors.New("no quorum")
			retry := next()
			s.Require().Equal(second.cmd, retry.cmd, "failed batch must be retried")
			s.Require().Empty(completed, "failed batch must retain tracking")

			cancel()
			select {
			case <-done:
				s.Require().FailNow("shutdown abandoned outstanding proposals")
			case <-time.After(20 * time.Millisecond):
			}
			third.done <- nil
			retry.done <- nil
			select {
			case <-done:
			case <-time.After(time.Second):
				s.Require().FailNow("shutdown did not drain proposals")
			}
			s.Require().Len(completed, 2)
			s.Require().Empty(started, "completed batches must not be resubmitted")
			s.Require().Empty(d.ackKeys)
			s.Require().Empty(d.deleteKeys)
			s.Require().Empty(d.acks)
			s.Require().Empty(d.pending)
		})
	}
}
