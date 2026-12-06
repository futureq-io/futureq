package raft

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/futureq-io/futureq/internal/repository"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
	"github.com/futureq-io/stormoar/v4/statemachine"
)

// DeliveryState shares one payload across independent logical deliveries.
// Group and universal subscriptions use generation-specific durable recipients.
// Disconnect and assignment changes never remove their delivery obligations.
type DeliveryState struct {
	// PublishBound rosters are committed atomically with the payload. Assignment
	// epochs fence workers, but cannot change a message's durable destinations.
	PublishBound bool
	Epoch        uint64
	Recipients   []string // sorted, unique frozen roster
	Acknowledged []byte   // bit i corresponds to Recipients[i]
	attempts     map[uint32]*deliverypb.DeliveryAttempt
	remaining    int // derived on read; updated only by the first ACK for a recipient
}

func (s *DeliveryState) Needs(recipient string) bool {
	if s == nil {
		return false
	}
	i := sort.SearchStrings(s.Recipients, recipient)
	return i < len(s.Recipients) && s.Recipients[i] == recipient && (i/8 >= len(s.Acknowledged) || s.Acknowledged[i/8]&(1<<uint(i%8)) == 0)
}

func (s *DeliveryState) complete() bool { return s.remaining == 0 }

func (s *DeliveryState) acknowledge(recipient string) bool {
	if !s.Needs(recipient) {
		return false
	}
	i := sort.SearchStrings(s.Recipients, recipient)
	s.Acknowledged[i/8] |= 1 << uint(i%8)
	if s.attempts != nil {
		delete(s.attempts, uint32(i))
		if len(s.attempts) == 0 {
			s.attempts = nil
		}
	}
	s.remaining--
	return true
}

type DeliveryAck struct {
	Key       []byte
	Recipient string
}

// CompletedAttempt identifies a recipient's attempt removed from its receipt.
type CompletedAttempt struct {
	Key   [utils.EventKeySize]byte
	Token [AttemptTokenSize]byte
}

type DeliveryPrepare struct {
	Key        []byte
	Epoch      uint64
	Recipients []string
}

const (
	MaxDeliveryPrepareItems = 256
	MaxDeliveryPrepareBytes = 256 << 10
	MaxDeliveryRecipients   = 1024
)

// DeliveryPrepared identifies every input, including payloads skipped because
// they were deleted or had no recipients. Results come from the committed
// state machine; callers need not assume an immediate follower Get is current.
type DeliveryPrepared struct {
	Key   []byte
	State *DeliveryState
}

func validatePrepares(items []DeliveryPrepare) error {
	if len(items) == 0 || len(items) > MaxDeliveryPrepareItems {
		return fmt.Errorf("delivery prepare batch must contain 1..%d items", MaxDeliveryPrepareItems)
	}
	seen := make(map[[utils.EventKeySize]byte]bool, len(items))
	views := make(map[prepareViewKey]bool)
	for _, item := range items {
		if len(item.Key) != utils.EventKeySize || seen[[utils.EventKeySize]byte(item.Key)] {
			return fmt.Errorf("invalid or duplicate delivery key")
		}
		seen[[utils.EventKeySize]byte(item.Key)] = true
		if len(item.Recipients) > MaxDeliveryRecipients {
			return fmt.Errorf("too many delivery recipients")
		}
		view := prepareView(item)
		if views[view] {
			continue
		}
		views[view] = true
		recipients := make(map[string]bool, len(item.Recipients))
		for _, recipient := range item.Recipients {
			recipient = deliveryRecipient(recipient)
			if len(recipient) <= 2 || (!strings.HasPrefix(recipient, "g:") && !strings.HasPrefix(recipient, "u:")) || recipients[recipient] {
				return fmt.Errorf("invalid or duplicate delivery recipient")
			}
			recipients[recipient] = true
		}
	}
	return nil
}

func MarshalPrepareDeliveryBatchCmd(items []DeliveryPrepare) ([]byte, error) {
	return marshalProtoPrepares(items, ProtoPrepareDeliveryBatchCmd)
}

// Validation completes before any mutations are added to the overlay.
func UnmarshalPrepareDeliveryBatchCmd(cmd []byte) ([]DeliveryPrepare, error) {
	if len(cmd) == 0 || (CommandType(cmd[0]) != ProtoPrepareDeliveryBatchCmd && CommandType(cmd[0]) != ProtoPrepareDeliveryCmd) {
		return nil, fmt.Errorf("invalid delivery prepare batch size or tag")
	}
	return unmarshalProtoPrepares(cmd)
}

func ReadDeliveryState(db storage.DB, key []byte) (*DeliveryState, error) {
	receipt, err := storage.ReadEventReceipt(db, key)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		return UnmarshalDeliveryState(receipt)
	}
	data, closer, err := db.Get(key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close() //nolint:errcheck
	return DeliveryStateFromEvent(storage.EventValue{Data: data})
}

// DeliveryStateFromEvent decodes the receipt without copying the payload.
func DeliveryStateFromEvent(value storage.EventValue) (*DeliveryState, error) {
	if value.Receipt != nil {
		return UnmarshalDeliveryState(value.Receipt)
	}
	_, receipt, err := repository.SplitStoredEvent(value.Data)
	if err != nil || len(receipt) == 0 {
		return nil, err
	}
	return UnmarshalDeliveryState(receipt)
}

func MarshalPrepareDeliveryCmd(key []byte, epoch uint64, recipients []string) ([]byte, error) {
	return marshalProtoPrepares([]DeliveryPrepare{{Key: key, Epoch: epoch, Recipients: recipients}}, ProtoPrepareDeliveryCmd)
}

func MarshalAckDeliveryBatchCmd(acks []DeliveryAck) ([]byte, error) {
	return marshalProtoAcks(acks)
}

// DeliveryBatch overlays uncommitted mutations so several prepares, ACKs, and
// deletes in one Dragonboat Update see each other, rather than stale DB reads.
// Call Flush before committing the storage batch to persist final receipts.
type DeliveryBatch struct {
	subscriptions     map[string]*deliverypb.SubscriptionRecord
	createdTopics     map[string]struct{}
	db                storage.DB
	batch             storage.Batch
	states            map[string]*DeliveryState
	messages          map[string][]byte
	overrides         map[string]struct{}
	dirty             map[string]bool
	archiveRefs       map[string]uint32
	archiveEntries    map[string]bool
	retryOwners       map[uint64]retryOwnerLease
	completedAttempts []CompletedAttempt
}

func NewDeliveryBatch(db storage.DB, batch storage.Batch) *DeliveryBatch {
	return &DeliveryBatch{db: db, batch: batch, states: make(map[string]*DeliveryState), messages: make(map[string][]byte)}
}

func (b *DeliveryBatch) ObserveStore(key, message []byte, state *DeliveryState) {
	b.messages[string(key)] = message
	b.states[string(key)] = state
}

// CompletedAttempts returns token-scoped notifications to publish after commit.
func (b *DeliveryBatch) CompletedAttempts() []CompletedAttempt { return b.completedAttempts }

func (b *DeliveryBatch) Delete(key []byte) error {
	state, err := b.load(key)
	if err != nil {
		return err
	}
	if state != nil {
		for i, attempt := range state.attempts {
			if err := b.deleteAttemptDeadline(key, state.Recipients[i], attempt); err != nil {
				return err
			}
		}
	}
	if err := b.batch.Delete(key); err != nil {
		return err
	}
	if _, updated := b.overrides[string(key)]; updated {
		if err := b.batch.Delete(storage.EventReceiptKey(key)); err != nil {
			return err
		}
		delete(b.overrides, string(key))
	}
	delete(b.messages, string(key))
	b.states[string(key)] = nil
	delete(b.dirty, string(key))
	return nil
}

func (b *DeliveryBatch) deleteAttemptDeadline(key []byte, recipient string, attempt *deliverypb.DeliveryAttempt) error {
	if len(attempt.GetToken()) == 0 {
		return nil
	}
	if err := b.batch.Delete(retryExpiryKey(&deliverypb.DeliveryAttemptTarget{
		Key: key, Recipient: recipient, Token: attempt.Token, DeadlineMs: attempt.DeadlineMs,
	})); err != nil {
		return err
	}
	b.completedAttempts = append(b.completedAttempts, CompletedAttempt{
		Key: [utils.EventKeySize]byte(key), Token: [AttemptTokenSize]byte(attempt.Token),
	})
	return nil
}

func (b *DeliveryBatch) acknowledgeRecipient(key []byte, state *DeliveryState, recipient string) error {
	if len(state.attempts) > 0 && state.Needs(recipient) {
		i := uint32(sort.SearchStrings(state.Recipients, recipient))
		attempt := state.attempts[i]
		if err := b.deleteAttemptDeadline(key, recipient, attempt); err != nil {
			return err
		}
	}
	state.acknowledge(recipient)
	return nil
}

func (b *DeliveryBatch) load(key []byte) (*DeliveryState, error) {
	id := string(key)
	if state, ok := b.states[id]; ok {
		return state, nil
	}
	var value storage.EventValue
	var receiptLoaded bool
	if events := storage.EventCacheFor(b.db); events != nil {
		value, receiptLoaded = events.Lookup(key)
	}
	keepMessage := value.Data != nil
	if !receiptLoaded {
		var err error
		value.Receipt, err = storage.ReadEventReceipt(b.db, key)
		if err != nil {
			return nil, err
		}
	}
	if value.Receipt == nil && value.Data == nil {
		data, closer, err := b.db.Get(key)
		if errors.Is(err, storage.ErrNotFound) {
			b.states[id] = nil
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		defer closer.Close() //nolint:errcheck
		value.Data = data
	}
	state, err := DeliveryStateFromEvent(value)
	if err != nil {
		return nil, err
	}
	var message []byte
	if keepMessage {
		message, _, err = repository.SplitStoredEvent(value.Data)
		if err != nil {
			return nil, err
		}
	}
	if value.Receipt != nil {
		b.noteReceiptOverride(id)
	}
	b.messages[id] = message
	b.states[id] = state
	return state, nil
}

// message loads the immutable payload only for commands that need it.
func (b *DeliveryBatch) message(key []byte) ([]byte, error) {
	id := string(key)
	data, present := b.messages[id]
	if !present || data != nil {
		return data, nil
	}
	value, closer, err := b.db.Get(key)
	if err != nil {
		return nil, err
	}
	defer closer.Close() //nolint:errcheck
	data, _, err = repository.SplitStoredEvent(value)
	if err != nil {
		return nil, err
	}
	data = bytes.Clone(data)
	b.messages[id] = data
	return data, nil
}

func (b *DeliveryBatch) noteReceiptOverride(id string) {
	if b.overrides == nil {
		b.overrides = make(map[string]struct{})
	}
	b.overrides[id] = struct{}{}
}

func (b *DeliveryBatch) save(key []byte, state *DeliveryState) {
	b.states[string(key)] = state
	if b.dirty == nil {
		b.dirty = make(map[string]bool)
	}
	b.dirty[string(key)] = true
}

// Flush writes each changed receipt once, without rewriting the event data.
func (b *DeliveryBatch) Flush() error {
	for key := range b.dirty {
		data, err := marshalDeliveryState(b.states[key])
		if err != nil {
			return err
		}
		if err := b.batch.Set(storage.EventReceiptKey([]byte(key)), data); err != nil {
			return err
		}
		b.noteReceiptOverride(key)
		delete(b.dirty, key)
	}
	return nil
}

// Prepare validates and applies a single-key preparation without wire encoding.
func (b *DeliveryBatch) Prepare(item DeliveryPrepare) (*DeliveryState, bool, error) {
	if len(item.Key) != utils.EventKeySize {
		return nil, false, fmt.Errorf("invalid delivery key length")
	}
	return b.prepare(item)
}

// PrepareBatch validates all inputs before changing the overlay.
func (b *DeliveryBatch) PrepareBatch(items []DeliveryPrepare) ([]DeliveryPrepared, [][]byte, error) {
	if err := ValidateDeliveryPrepares(items); err != nil {
		return nil, nil, err
	}
	return b.prepareBatch(items)
}

func (b *DeliveryBatch) prepareBatch(items []DeliveryPrepare) ([]DeliveryPrepared, [][]byte, error) {
	results := make([]DeliveryPrepared, 0, len(items))
	var deleted [][]byte
	for _, item := range items {
		state, removed, err := b.prepare(item)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, DeliveryPrepared{Key: item.Key, State: state})
		if removed {
			deleted = append(deleted, item.Key)
		}
	}
	return results, deleted, nil
}

// Acknowledge applies typed ACKs to the same overlay used by Raft commands.
func (b *DeliveryBatch) Acknowledge(acks []DeliveryAck) ([][]byte, error) {
	var deleted [][]byte
	for _, ack := range acks {
		state, err := b.load(ack.Key)
		if err != nil {
			return nil, err
		}
		recipient := deliveryRecipient(ack.Recipient)
		if state == nil || !state.Needs(recipient) {
			continue
		}
		if err := b.acknowledgeRecipient(ack.Key, state, recipient); err != nil {
			return nil, err
		}
		if state.complete() {
			if err := b.Delete(ack.Key); err != nil {
				return nil, err
			}
			deleted = append(deleted, ack.Key)
		} else {
			b.save(ack.Key, state)
		}
	}
	return deleted, nil
}

func (b *DeliveryBatch) Apply(cmd []byte) (statemachine.Result, [][]byte, error) {
	if len(cmd) == 0 {
		return statemachine.Result{}, nil, fmt.Errorf("empty delivery command")
	}
	switch CommandType(cmd[0]) {
	case ProtoPrepareDeliveryBatchCmd:
		items, err := UnmarshalPrepareDeliveryBatchCmd(cmd)
		if err != nil {
			return statemachine.Result{}, nil, err
		}
		results, deleted, err := b.prepareBatch(items)
		if err != nil {
			return statemachine.Result{}, nil, err
		}
		data, err := marshalPrepared(results)
		return statemachine.Result{Value: uint64(len(results)), Data: data}, deleted, err
	case ProtoPrepareDeliveryCmd:
		items, err := unmarshalProtoPrepares(cmd)
		if err != nil {
			return statemachine.Result{}, nil, err
		}
		if len(items) != 1 {
			return statemachine.Result{}, nil, fmt.Errorf("single prepare must contain one key")
		}
		prepare := items[0]

		state, removed, err := b.Prepare(prepare)
		if err != nil {
			return statemachine.Result{}, nil, err
		}
		if removed {
			return statemachine.Result{}, [][]byte{prepare.Key}, nil
		}
		if state == nil {
			return statemachine.Result{}, nil, nil
		}
		data, err := marshalDeliveryState(state)
		return statemachine.Result{Value: 1, Data: data}, nil, err

	case ProtoAckDeliveryBatchCmd:
		acks, err := unmarshalProtoAcks(cmd[1:])
		if err != nil {
			return statemachine.Result{}, nil, err
		}

		deleted, err := b.Acknowledge(acks)
		return statemachine.Result{Value: uint64(len(deleted))}, deleted, err
	default:
		return statemachine.Result{}, nil, fmt.Errorf("invalid delivery command %d", cmd[0])
	}
}

func (b *DeliveryBatch) prepare(prepare DeliveryPrepare) (*DeliveryState, bool, error) {
	state, err := b.load(prepare.Key)
	if err != nil {
		return nil, false, err
	}
	if _, exists := b.messages[string(prepare.Key)]; !exists {
		return nil, false, nil
	}
	if state == nil {
		if len(prepare.Recipients) == 0 {
			return nil, false, nil
		}
		state = newDeliveryState(prepare.Epoch, prepare.Recipients)
	} else if prepare.Epoch > state.Epoch {
		active := make(map[string]bool, len(prepare.Recipients))
		for _, recipient := range prepare.Recipients {
			active[deliveryRecipient(recipient)] = true
		}
		// Fixed named interests and ACK bits survive re-preparation. Only
		// vanished ephemeral universal interests are completed on epoch change.
		for _, recipient := range state.Recipients {
			if strings.HasPrefix(recipient, "u:") && !active[recipient] {
				if err := b.acknowledgeRecipient(prepare.Key, state, recipient); err != nil {
					return nil, false, err
				}
			}
		}
		state.Epoch = prepare.Epoch
	}
	if state.complete() {
		return nil, true, b.Delete(prepare.Key)
	}
	b.save(prepare.Key, state)
	return state, false, nil
}
