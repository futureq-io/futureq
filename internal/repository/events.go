package repository

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	storagepb "github.com/futureq-io/protocol/proto/go/storage"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// LastIDKey persists the highest applied event ID. Snapshots include it
// (full DB scan), so recovery restores it automatically.
var LastIDKey = []byte("metadata/event-repo/last-id")

// The broker prepends this private protobuf field to stored messages. Keeping
// it first lets receipt-only readers skip the message bytes entirely. Ordinary
// StoredMessage decoders ignore the field.
const storedReceiptField protowire.Number = 50000

var storedReceiptTag = protowire.AppendTag(nil, storedReceiptField, protowire.BytesType)

func EncodeStoredEvent(message, receipt []byte) ([]byte, error) {
	if len(receipt) == 0 {
		return message, nil
	}
	size, err := storedEventSize(len(message), len(receipt))
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, size)
	data = append(data, storedReceiptTag...)
	data = protowire.AppendBytes(data, receipt)
	return append(data, message...), nil
}

func storedEventSize(messageLen, receiptLen int) (int, error) {
	// Add the small header in uint64 because receiptLen can be as large as MaxInt.
	headerLen := len(storedReceiptTag) + protowire.SizeVarint(uint64(receiptLen))
	prefixLen := uint64(receiptLen) + uint64(headerLen)
	if prefixLen > uint64(math.MaxInt)-uint64(messageLen) {
		return 0, errors.New("encoded event size exceeds int range")
	}
	return int(prefixLen + uint64(messageLen)), nil
}

// SplitStoredEvent returns slices into value. An event may have no receipt
// before an internal prepare command establishes its recipients.
func SplitStoredEvent(value []byte) (message, receipt []byte, err error) {
	if !bytes.HasPrefix(value, storedReceiptTag) {
		return value, nil, nil
	}
	body := value[len(storedReceiptTag):]
	receipt, n := protowire.ConsumeBytes(body)
	if n < 0 {
		return nil, nil, protowire.ParseError(n)
	}
	return body[n:], receipt, nil
}

// CurrentEventReceipt reads an override from the same view as the stored event
// and falls back to the receipt embedded on publication.
func CurrentEventReceipt(db storage.Getter, key, value []byte) ([]byte, error) {
	receipt, err := storage.ReadEventReceipt(db, key)
	if err != nil || receipt != nil {
		return receipt, err
	}
	_, receipt, err = SplitStoredEvent(value)
	return receipt, err
}

// EventRepository builds event keys and stores events.
//
// NextID reserves IDs locally for standalone writes and Raft proposals. Raft
// ordered apply advances stale proposed IDs past its durable high-water mark,
// so in-flight reservations from different leaders cannot overwrite each other.
type EventRepository struct {
	db         storage.DB
	logger     *zap.Logger
	nextID     atomic.Uint64
	bucketSize time.Duration
}

func NewEventRepository(db storage.DB, logger *zap.Logger, bucketSize time.Duration) (*EventRepository, error) {
	repo := &EventRepository{
		db:         db,
		logger:     logger,
		bucketSize: bucketSize,
	}

	// Restore the durable last-id so a restarted node never reuses IDs.
	val, closer, err := db.Get(LastIDKey)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
	} else {
		repo.nextID.Store(binary.BigEndian.Uint64(val))
		closer.Close() //nolint:errcheck
	}

	return repo, nil
}

// NextID reserves a new monotonic event ID. Must only be called on the Raft
// leader (or the single node in standalone mode) while building a batch.
// This reservation is local, not replicated. Raft ordered apply may assign a
// higher ID after a leader handoff or out-of-order proposal. Failed proposals
// can leave gaps.
func (er *EventRepository) NextID() uint64 {
	return er.nextID.Add(1)
}

// StoreWithBatch writes a standalone message and its receipt under the supplied
// ID in a randomly selected virtual shard. It returns the 25-byte event key.
func (er *EventRepository) StoreWithBatch(b storage.Batch, id uint64, msg *storagepb.StoredMessage, receipt []byte, shardCount int) ([]byte, error) {
	fireAtMs := msg.EnqueuedAtUnixMs + msg.DelayMs
	bucket := utils.CalculateBucket(fireAtMs, er.bucketSize)
	// Standalone always uses a virtual shard. The payload retains the exact
	// due time when the time bucket exceeds what fits in the key.
	bucket, slot := utils.ChooseStorageBucket(min(bucket, utils.MaxVirtualTimeBucket), shardCount)
	key := utils.ShardStorageBucket(slot, bucket).EventKey(utils.TopicHash(msg.Topic), id)

	data, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal message for topic %q: %w", msg.Topic, err)
	}

	value, err := EncodeStoredEvent(data, receipt)
	if err != nil {
		return nil, err
	}
	if err := storage.SetPublishedEvent(b, key, value); err != nil {
		return nil, err
	}

	// Standalone path only — the Raft path persists last-id per entry.
	if err := er.PersistLastID(b, id); err != nil {
		return nil, err
	}

	for _, idx := range msg.GetIndexes() {
		idxBytes, err := proto.Marshal(idx)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal index to bytes: %w", err)
		}

		if err := b.Set(idxBytes, key); err != nil {
			return nil, err
		}
	}

	return key, nil
}

// StoreRawWithBatch stores raw message bytes under the final ID selected by
// ordered Raft apply. It does not allocate or validate IDs itself.
// It returns the 25-byte event key for the caller to use as a delivery_tag.
func (er *EventRepository) StoreRawWithBatch(b storage.Batch, id uint64, bucket utils.StorageBucket, topicHash uint64, indexes [][]byte, msg []byte) ([]byte, error) {
	key := bucket.EventKey(topicHash, id)

	if err := storage.SetPublishedEvent(b, key, msg); err != nil {
		return nil, err
	}

	for _, idx := range indexes {
		if err := b.Set(idx, key); err != nil {
			return nil, err
		}
	}

	return key, nil
}

// ObserveID advances the local reservation counter past id. Replicas call this
// when applying commands (or after snapshot recovery) to move future local
// proposals past applied IDs. Ordered apply remains the uniqueness authority;
// uncommitted reservations from another leader are not visible here.
func (er *EventRepository) ObserveID(id uint64) {
	for {
		cur := er.nextID.Load()
		if id <= cur || er.nextID.CompareAndSwap(cur, id) {
			return
		}
	}
}

// PersistLastID adds the durable last-id to an existing batch, piggybacking
// on its commit — no extra fsync.
func (er *EventRepository) PersistLastID(b storage.Batch, id uint64) error {
	idBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(idBytes, id)
	return b.Set(LastIDKey, idBytes)
}

func (er *EventRepository) DeleteWithBatch(b storage.Batch, key []byte) error {
	if err := b.Delete(key); err != nil {
		return err
	}
	return b.Delete(storage.EventReceiptKey(key))
}
