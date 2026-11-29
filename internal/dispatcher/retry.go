package dispatcher

import (
	"sync"
	"sync/atomic"
	"time"

	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/pkg/utils"
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
)

type retryIdentity [utils.EventKeySize + raft.AttemptTokenSize]byte

type retryCoordination struct {
	mu          sync.Mutex
	outcomes    map[retryIdentity]struct{}
	manualSlots map[retryIdentity]func() bool
	autoACKs    map[retryIdentity]*RetryAutoACK
	authorizing map[retryIdentity]struct{}
	refunds     map[retryIdentity]*retryRefund
	expiring    map[retryIdentity]struct{}
	transports  map[[utils.EventKeySize]byte]map[retryIdentity]retryTransport
	recovery    uint64
	draining    bool
	owner       []byte
	until       atomic.Pointer[time.Time]
}

type retryTransport struct {
	recipient          string
	deadline           time.Time
	messageExpiresAtMs int64
	timer              *time.Timer
}

type retryRefund struct {
	command  *deliverypb.RetryCommand
	retryAt  time.Time
	inFlight bool
}

func identifyRetry(target *deliverypb.DeliveryAttemptTarget) retryIdentity {
	var id retryIdentity
	copy(id[:utils.EventKeySize], target.Key)
	copy(id[utils.EventKeySize:], target.Token)
	return id
}

type retryOutcome struct {
	command     *deliverypb.RetryCommand
	onCommitted func()
}

// RetryAutoACK reserves an automatic outcome slot until transport reports its result.
type RetryAutoACK struct {
	ledger            *DeliveryLedger
	id                retryIdentity
	outcome           retryOutcome
	sendingFinalFrame bool // guarded by ledger.retry.mu until Finish
}

// BeginFinalFrame returns the deadline for closing a stalled send and holds off
// expiry until Finish can report the result. A zero deadline rejects transport.
func (a *RetryAutoACK) BeginFinalFrame(first bool, canSend func() bool) time.Time {
	return a.ledger.beginRetryFrame(a.id, first, a, canSend)
}

// Finish releases the slot or queues the ACK after a successful send. The
// reservation remains usable when the broker stops admitting new outcomes.
func (a *RetryAutoACK) Finish(sent bool) bool {
	l := a.ledger
	l.retry.mu.Lock()
	defer l.retry.mu.Unlock()
	if l.retry.autoACKs[a.id] != a {
		return false
	}
	defer l.releaseRetryAutoACKLocked(a.id)
	if _, expiring := l.retry.expiring[a.id]; !sent || expiring || !l.retryOwnerActive() {
		return false
	}
	a.outcome.command.NowMs = time.Now().UnixMilli()
	// The automatic queue stays open during shutdown until all reservations
	// are released, and this send already owns one of its slots.
	l.retryAutoACKOutcomes <- a.outcome
	l.trackRetryOutcomeLocked(a.id)
	return true
}
