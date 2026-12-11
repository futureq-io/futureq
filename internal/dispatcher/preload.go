package dispatcher

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/futureq-io/futureq/internal/metrics"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/repository"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
	"google.golang.org/protobuf/proto"
)

// Entries own decoded protobuf data. Default proto.Unmarshal copies byte fields;
// no iterator-owned memory survives discovery.
type preloadCandidate struct {
	key     [utils.EventKeySize]byte
	ready   bool // charged to the independent overdue admission allowance
	due     int64
	payload cachedPayload
}

// cachedPayload holds the message and receipt from one storage read.
type cachedPayload struct {
	message  *deliverypb.StoredDeliveryMessage
	receipt  *raft.DeliveryState
	revision uint64
	tracked  bool
	version  *storage.EventVersion
}

func cachePayload(value []byte) (cachedPayload, error) {
	return decodePayload(value, "discovery")
}

func decodePayload(value []byte, stage string) (cachedPayload, error) {
	data, receipt, err := repository.SplitStoredEvent(value)
	if err != nil {
		return cachedPayload{}, err
	}
	var payload cachedPayload
	if len(receipt) != 0 {
		payload.receipt, err = raft.UnmarshalDeliveryState(receipt)
		if err != nil {
			return cachedPayload{}, err
		}
	}
	payload.message = new(deliverypb.StoredDeliveryMessage)
	metrics.DeliveryPayloadDecodesTotal.WithLabelValues(stage).Inc()
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, payload.message); err != nil {
		return cachedPayload{}, err
	}
	return payload, nil
}

func eventRevision(db storage.DB) (uint64, bool) {
	if revision, ok := db.(storage.CacheRevisioner); ok {
		return revision.CacheRevision(), true
	}
	return 0, false
}

func beginEventObservation(db storage.DB) (*storage.EventObservation, uint64, bool) {
	if events := storage.EventCacheFor(db); events != nil {
		return events.BeginObservation(), 0, false
	}
	revision, tracked := eventRevision(db)
	return nil, revision, tracked
}

type topicPreload struct {
	heapShift        uint         // 0/1: typed binary; 2/3: typed 4-ary/8-ary
	readyCount       int          // scheduler-owned due credits; future entries are charged separately
	repairGeneration uint64       // fences cursor resets against older scan results
	repairWatch      bool         // standalone notification inbox is registered for this topic
	valid            *atomic.Bool // optional generation fence, set by the production owner
	epoch            uint64
	assignmentEpoch  uint64
	after            []byte // independent of the live due cursor; never a watermark
	items            candidateHeap
	keyMu            sync.RWMutex // protects keys only; never held across storage or Hub calls
	keys             map[[utils.EventKeySize]byte]bool
	scanNext         bool
	futureScanAfter  time.Time // scheduler-owned speculative scan deadline
	futureScanIdle   time.Duration
	shardScans       []shardScanState // scheduler-owned cursors for parallel discovery
	nextShardScan    int
	nextDueShardScan int
	sharded          bool
	layouts          int
	layoutRevision   uint64
	layoutProbeAt    time.Time
	revision         uint64
	revisionWatch    *storage.TopicRevision
	shardRevisions   *storage.TopicRevisionSnapshot
	dueBeforeRefresh bool
}

// Discovery reads this small synchronized index without copying the entire
// preload. Heaps and accounting remain exclusively scheduler-owned.
func (p *topicPreload) hasKey(key [utils.EventKeySize]byte) bool {
	p.keyMu.RLock()
	defer p.keyMu.RUnlock()
	return p.keys[key]
}

func (p *topicPreload) addKey(key [utils.EventKeySize]byte) {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	if p.keys == nil {
		p.keys = make(map[[utils.EventKeySize]byte]bool)
	}
	p.keys[key] = true
}

func (p *topicPreload) removeKey(key [utils.EventKeySize]byte) {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	delete(p.keys, key)
}

func (p *topicPreload) clearKeys() {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	p.keys = nil
}

// Each collection path calls this once, after closing its iterator. Keeping the
// aggregate and path samples together prevents preload work disappearing from
// the existing scan-cost panels. Cache residency time is deliberately excluded.
func observeCollection(path string, started time.Time) {
	elapsed := float64(time.Since(started).Microseconds()) / 1000
	metrics.DeliveryScanDurationMs.Observe(elapsed)
	metrics.DeliveryCollectionDurationMs.WithLabelValues(path).Observe(elapsed)
}

// compact bounds backing capacity and clears drained maps without keeping
// payload references in unused heap slots.
func (p *topicPreload) compact() {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	if len(p.items) == 0 {
		p.items, p.keys = nil, nil // release capacity when a topic drains
	} else if len(p.items) <= cap(p.items)/4 {
		items := make(candidateHeap, len(p.items))
		copy(items, p.items)
		p.items = items
		p.keys = make(map[[utils.EventKeySize]byte]bool, len(items))
		for _, candidate := range items {
			p.keys[candidate.key] = true
		}
	}
}

// Plan from the persisted layouts and add layouts observed in committed writes.
// Unchanged layouts keep their lane cursors and idle hints.
func (p *topicPreload) planShardScans(view InterestView, workers, layouts int) {
	if len(p.shardScans) == 0 || p.layouts != layouts {
		p.layouts = layouts
		p.shardScans = splitShardScans(view, workers, layouts)
		p.nextShardScan, p.nextDueShardScan = 0, 0
	}
}
