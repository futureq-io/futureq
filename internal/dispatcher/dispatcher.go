package dispatcher

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futureq-io/futureq/internal/app"
	"github.com/futureq-io/futureq/internal/config"
	"github.com/futureq-io/futureq/internal/metrics"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	"go.uber.org/zap"
)

// inFlightEntry tracks a single message that has been sent to a consumer but
// not yet acknowledged.
type inFlightEntry struct {
	dispatchedAt time.Time
	topic        string
}

// Dispatcher scans the storage engine for messages that are due for delivery
// and dispatches them to connected consumers via the Hub.
//
// Key design choices:
//   - Per-topic range scans using the topic-first key layout
//   - Only scans topics with connected consumers (active-topic set from Hub)
//   - Tracks in-flight messages per key; cleans up on consumer disconnect
//   - Performs TTL checks at dispatch time; expired messages are batched for deletion
//   - Snapshot-based iteration (never blocks concurrent writes)
type Dispatcher struct {
	db              storage.DB
	hub             *Hub
	deleter         *Deleter
	logger          *zap.Logger
	interval        time.Duration
	inFlightTimeout time.Duration
	wakeCh          chan struct{}
	inFlight        sync.Map // key: string(pebbleKey) → *inFlightEntry
	// Installed before Run. Cluster reads also refresh the bounded metadata permit.
	ReadBarrier                func() error
	PublishedReceipts          bool                                              // dispatch directly from the published event
	PrepareDelivery            func(string, []byte) (*raft.DeliveryState, error) // legacy single-key hook
	PrepareBatch               func(context.Context, []raft.DeliveryPrepare) (map[string]*raft.DeliveryState, error)
	ReconcileBatch             func(context.Context, []raft.DeliveryPrepare) (map[string]*raft.DeliveryState, error)
	MaintenanceRecipients      func(string) (uint64, []string, bool)
	Limits                     ScanLimits
	HeapType                   config.HeapType // installed before Run; changing the heap requires a restart
	TimeBucket                 time.Duration
	RepairScanInterval         time.Duration
	RepairScanWorkBudget       time.Duration
	cursors                    map[string]*scanCursor // owned by the scheduler
	DiscoveryWorkers           int
	ShardWorkers               int
	PreloadScanIdleMaxInterval time.Duration
	PreloadLookahead           time.Duration
	PreloadMaxMessages         int
	preloads                   map[string]*topicPreload // owned by the scheduler
	preloadCount               int
	readyCount                 int // scheduler-owned due admission, separate from future cap
}

// NewDispatcher constructs a Dispatcher.
func NewDispatcher(
	db storage.DB,
	hub *Hub,
	deleter *Deleter,
	interval time.Duration,
	inFlightTimeout time.Duration,
	wakeCh chan struct{},
	logger *zap.Logger,
) *Dispatcher {
	hub.SetDeliveryTimeout(inFlightTimeout)
	bucket := time.Millisecond
	if app.A != nil {
		bucket = app.A.Config().Delivery.TimeBucket
	}
	defaults := config.DefaultDelivery()
	return &Dispatcher{
		HeapType:                   defaults.HeapType,
		DiscoveryWorkers:           defaults.DiscoveryWorkers,
		ShardWorkers:               defaults.ShardWorkers,
		RepairScanInterval:         defaults.RepairScanInterval,
		RepairScanWorkBudget:       defaults.RepairScanWorkBudget,
		PreloadScanIdleMaxInterval: defaults.PreloadScanIdleMaxInterval,
		db:                         db,
		hub:                        hub,
		deleter:                    deleter,
		logger:                     logger.Named("dispatcher"),
		interval:                   interval,
		inFlightTimeout:            inFlightTimeout,
		wakeCh:                     wakeCh,
		Limits:                     DefaultScanLimits(),
		TimeBucket:                 bucket,
		cursors:                    make(map[string]*scanCursor),
	}
}

// RemoveInFlight removes a message from the in-flight tracker by key, making
// it eligible for re-dispatch if it still exists in storage.
func (d *Dispatcher) RemoveInFlight(key []byte) {
	d.inFlight.Delete(string(key))
}

// RemoveInFlightBatch removes multiple keys from the in-flight tracker.
// Called by the state machine's OnDeleteKeys callback after Raft applies a
// DeleteBatchCmd — at that point the keys are gone from all replicas.
func (d *Dispatcher) RemoveInFlightBatch(keys [][]byte) {
	for _, k := range keys {
		d.inFlight.Delete(string(k))
	}
}

// Run is the dispatcher event loop. It blocks until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	d.runPipeline(ctx)
}

// dispatchAll is also used by synchronous correctness tests. Each topic gets
// one bounded chunk; production Run submits those chunks to a fixed worker pool.
func (d *Dispatcher) dispatchAll() int {
	d.hub.ExpireInFlight(time.Now())
	if !d.hub.HasConsumers() || !d.refreshPermit(context.Background()) {
		return 0
	}
	total := 0
	for _, topic := range d.hub.ActiveTopics() {
		total += d.dispatchTopic(topic, time.Now().UnixMilli())
	}
	return total
}

func (d *Dispatcher) dispatchTopic(topic string, nowMs int64) int {
	chunk := d.collectScheduledTopic(topic, nowMs)
	if len(chunk.items) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.Limits.ValidationTimeout)
	defer cancel()
	states, err := d.prepareChunk(ctx, chunk)
	validationDeadline, _ := ctx.Deadline()
	chunk.validationTime = d.Limits.ValidationTimeout - time.Until(validationDeadline)
	if err != nil {
		d.logger.Warn("failed to prepare delivery batch", zap.Error(err))
		return 0
	}
	if !d.authorizePrepared(ctx, states) {
		return 0
	}
	return d.deliverChunk(chunk, states)
}

// isInFlight checks if a key is currently in-flight and not yet timed out.
// If the entry has timed out, it is removed and the key is eligible for
// re-dispatch.
func (d *Dispatcher) isInFlight(key []byte) bool {
	entry, exists := d.inFlight.Load(string(key))
	if !exists {
		return false
	}

	e := entry.(*inFlightEntry)
	if time.Since(e.dispatchedAt) < d.inFlightTimeout {
		return true
	}

	// Timed out — allow re-dispatch.
	if d.inFlight.CompareAndDelete(string(key), entry) {
		d.hub.RemoveDeletedBatch([][]byte{key})
	}
	return false
}

// isExpired returns true if the message's TTL has elapsed.
func isExpired(msg interface {
	GetTtlMs() int64
	GetEnqueuedAtUnixMs() int64
}, nowMs int64) bool {
	if msg.GetTtlMs() <= 0 {
		return false
	}
	return nowMs >= msg.GetEnqueuedAtUnixMs()+msg.GetTtlMs()
}

type ScanLimits struct {
	Candidates        int
	Examined          int
	Bytes             int
	WorkTime          time.Duration
	ValidationTimeout time.Duration
	Workers           int
}

func DefaultScanLimits() ScanLimits {
	return ScanLimits{Candidates: 64, Examined: 256, Bytes: raft.MaxDeliveryPrepareBytes, WorkTime: 5 * time.Millisecond, ValidationTimeout: 250 * time.Millisecond, Workers: 2}
}

type deliveryChunk struct {
	unfit          bool // at least one recipient command cannot fit even an empty batch
	topic          string
	items          []raft.DeliveryPrepare
	scanStarted    int64
	maintenance    bool
	started        time.Time
	oldestDueMs    int64
	payloads       map[string]cachedPayload
	generation     *atomic.Bool
	validationTime time.Duration // preparation time charged to published receipt validation
}

const maintenanceTopic = "\x00delivery-maintenance"

func (d *Dispatcher) refreshPermit(ctx context.Context) bool {
	if err := ctx.Err(); err != nil {
		return false
	}
	started := time.Now()
	defer func() { metrics.ReadBarrierDurationMs.Observe(float64(time.Since(started).Microseconds()) / 1000) }()
	if d.ReadBarrier != nil {
		return d.ReadBarrier() == nil
	}
	if app.A != nil && app.A.NodeHost != nil {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := app.A.NodeHost.SyncRead(callCtx, app.A.Config().Cluster.ShardID, nil)
		return err == nil
	}
	return true
}

func (d *Dispatcher) newDiscoveryScanner() discoveryScanner {
	return discoveryScanner{
		db:                    d.db,
		hub:                   d.hub,
		deleter:               d.deleter,
		logger:                d.logger,
		timeBucket:            d.TimeBucket,
		repairScanInterval:    d.RepairScanInterval,
		repairScanWorkBudget:  d.RepairScanWorkBudget,
		limits:                d.Limits,
		lookahead:             d.PreloadLookahead,
		maintenanceRecipients: d.MaintenanceRecipients,
		checkPrepareSize:      true,
	}
}

func (d *Dispatcher) collectTopic(topic string, nowMs int64) deliveryChunk {
	scanner := d.newDiscoveryScanner()
	chunk, cursor := scanner.collectTopic(topic, nowMs, d.cursors[topic])
	if cursor != nil {
		d.cursors[topic] = cursor
	}
	return chunk
}

func (d *Dispatcher) collectMaintenance() deliveryChunk {
	scanner := d.newDiscoveryScanner()
	chunk, cursor := scanner.collectMaintenance(d.cursors[maintenanceTopic])
	if cursor != nil {
		d.cursors[maintenanceTopic] = cursor
	}
	return chunk
}

func (d *Dispatcher) forgetCursor(topic string) {
	d.cursors[topic].close()
	delete(d.cursors, topic)
}

func (d *Dispatcher) prepareChunk(ctx context.Context, chunk deliveryChunk) (map[string]*raft.DeliveryState, error) {
	if d.PublishedReceipts && !chunk.maintenance {
		return nil, ctx.Err() // published events are validated at enqueue
	}
	if !chunk.maintenance {
		items := make([]raft.DeliveryPrepare, 0, len(chunk.items))
		for _, item := range chunk.items {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			payload := chunk.payloads[string(item.Key)]
			msg := payload.message
			if msg == nil {
				metrics.DeliveryPreparePayloadCacheTotal.WithLabelValues("fallback").Inc()
				refreshed, err := d.readPayload(item.Key, "preparation")
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				msg = refreshed.message
				if msg == nil {
					continue
				}
				if chunk.payloads != nil {
					chunk.payloads[string(item.Key)] = refreshed
				}
			} else {
				metrics.DeliveryPreparePayloadCacheTotal.WithLabelValues("cache").Inc()
			}
			now := time.Now().UnixMilli()
			if now < msg.EnqueuedAtUnixMs+msg.DelayMs || isExpired(msg, now) {
				continue
			}
			items = append(items, item)
		}
		chunk.items = items
	}
	if len(chunk.items) == 0 {
		return nil, nil
	}
	if chunk.maintenance && d.ReconcileBatch != nil {
		return d.ReconcileBatch(ctx, chunk.items)
	}
	if d.PrepareBatch != nil {
		return d.PrepareBatch(ctx, chunk.items)
	}
	states := make(map[string]*raft.DeliveryState, len(chunk.items))
	if d.PrepareDelivery != nil {
		for _, item := range chunk.items {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			state, err := d.PrepareDelivery(chunk.topic, item.Key)
			if err != nil {
				return nil, err
			}
			states[string(item.Key)] = state
		}
	}
	return states, nil
}

func (d *Dispatcher) deliverChunk(chunk deliveryChunk, states map[string]*raft.DeliveryState) int {
	if chunk.maintenance {
		return 0
	}
	defer func() {
		metrics.DispatchPassDurationMs.Observe(float64(time.Since(chunk.started).Microseconds()) / 1000)
	}()
	preparedReceipts := d.PrepareBatch != nil || d.PrepareDelivery != nil
	usesReceipts := d.PublishedReceipts || preparedReceipts
	var events *storage.EventCache
	if d.PublishedReceipts {
		events = storage.EventCacheFor(d.db)
	}
	validationTime := chunk.validationTime
	var receiptReadTime time.Duration
	if d.PublishedReceipts {
		defer func() {
			metrics.DeliveryPrepareDurationMs.WithLabelValues("batch").Observe(float64(receiptReadTime.Microseconds()) / 1000)
		}()
	}
	delivered := 0
	for _, item := range chunk.items {
		if d.PublishedReceipts && validationTime >= d.Limits.ValidationTimeout {
			break
		}
		if chunk.generation != nil && !chunk.generation.Load() {
			break
		}
		if !d.hub.DeliveryPermitted() {
			metrics.DeliveryRejectedTotal.WithLabelValues("permit").Inc()
			break
		}
		if !d.hub.DeliveryViewCurrent(chunk.topic, item.Epoch) {
			break
		}
		manifest := states[string(item.Key)]
		if !d.PublishedReceipts && preparedReceipts && manifest == nil {
			continue
		}
		payload := chunk.payloads[string(item.Key)]
		msg := payload.message
		now := time.Now().UnixMilli()
		if msg != nil && isExpired(msg, now) {
			d.deleter.MarkExpired(item.Key, chunk.topic, "dispatcher")
			continue
		}
		current := payload.receipt
		var err error
		var readStarted time.Time
		var version *storage.EventVersion
		if events != nil {
			var value []byte
			var hit bool
			started := time.Now()
			value, version, hit, err = events.Load(d.db, item.Key)
			if !hit {
				readStarted = started
			}
			if err == nil {
				switch {
				case version == payload.version && msg != nil:
					metrics.DeliveryPayloadCacheTotal.WithLabelValues("cache").Inc()
				case msg != nil:
					metrics.DeliveryPayloadCacheTotal.WithLabelValues("cache").Inc()
					current, err = raft.DeliveryStateFromEvent(value)
				default:
					metrics.DeliveryPayloadCacheTotal.WithLabelValues("fallback").Inc()
					if !hit {
						metrics.DeliveryPayloadReadsTotal.Inc()
					}
					payload, err = decodePayload(value, "delivery")
					msg, current = payload.message, payload.receipt
				}
			}
		} else if msg != nil && usesReceipts {
			metrics.DeliveryPayloadCacheTotal.WithLabelValues("cache").Inc()
			revision, tracked := eventRevision(d.db)
			if !d.PublishedReceipts || !tracked || !payload.tracked || revision != payload.revision {
				readStarted = time.Now()
				current, err = raft.ReadDeliveryState(d.db, item.Key)
			}
		} else {
			metrics.DeliveryPayloadCacheTotal.WithLabelValues("fallback").Inc()
			metrics.DeliveryPayloadReadsTotal.Inc()
			readStarted = time.Now()
			payload, err = d.readPayload(item.Key, "delivery")
			msg, current = payload.message, payload.receipt
		}
		if !readStarted.IsZero() {
			elapsed := time.Since(readStarted)
			validationTime += elapsed
			receiptReadTime += elapsed
		}
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrEventUpdating) {
			continue
		}
		if err != nil {
			metrics.DeliveryRejectedTotal.WithLabelValues("receipt_read").Inc()
			d.logger.Warn("stored event read failed", zap.Error(err))
			continue
		}
		if msg == nil {
			continue
		}
		if usesReceipts {
			if current == nil || (!current.PublishBound && (d.PublishedReceipts || current.Epoch != item.Epoch)) {
				continue
			}
			manifest = current
			if d.PublishedReceipts {
				metrics.DeliveryManifestHitsTotal.Inc()
			}
		}
		now = time.Now().UnixMilli()
		if isExpired(msg, now) {
			d.deleter.MarkExpired(item.Key, chunk.topic, "dispatcher")
			continue
		}
		if now < msg.EnqueuedAtUnixMs+msg.DelayMs {
			continue
		}
		queued := &pb.QueueMessage{Topic: msg.Topic, Payload: msg.Payload, DeliveryTag: item.Key, EnqueuedAtUnixMs: msg.EnqueuedAtUnixMs, DelayMs: msg.DelayMs, MaxRetries: msg.MaxRetries}
		if chunk.generation != nil && !chunk.generation.Load() {
			break
		}
		var sentTo []string
		var ttlDeadline int64
		if msg.GetTtlMs() > 0 {
			ttlDeadline = msg.GetEnqueuedAtUnixMs() + msg.GetTtlMs()
		}
		var event *queuedEvent
		if version != nil || ttlDeadline != 0 {
			event = &queuedEvent{version: version, ttlDeadline: ttlDeadline}
		}
		if events == nil {
			sentTo = d.hub.dispatchPrepared(chunk.topic, queued, item.Key, manifest, event)
		} else {
			events.WithCurrent(item.Key, version, func() {
				sentTo = d.hub.dispatchPrepared(chunk.topic, queued, item.Key, manifest, event)
			})
		}
		if len(sentTo) == 0 {
			continue
		}
		delivered++
		// Preserve the legacy scan-start measurement's explicit semantics.
		metrics.DeliveryLatencyMs.WithLabelValues(chunk.topic).Observe(float64(max(0, chunk.scanStarted-msg.EnqueuedAtUnixMs)))
		metrics.DeliveryOverheadMs.WithLabelValues(chunk.topic).Observe(float64(max(0, chunk.scanStarted-msg.EnqueuedAtUnixMs-msg.DelayMs)))
		for _, group := range sentTo {
			metrics.MessagesDispatchedTotal.WithLabelValues(chunk.topic, group).Inc()
		}
	}
	return delivered
}

// A publish-bound receipt was applied atomically with its payload on this
// replica. No delivery-time write or read-after-write catch-up is required.
// Continue to enforce the bounded ownership permit at enqueue and actual Send.
// Legacy preparation jobs retain their post-proposal barrier.
func (d *Dispatcher) authorizePrepared(ctx context.Context, states map[string]*raft.DeliveryState) bool {
	if needsPreparationBarrier(states) {
		return d.refreshPermit(ctx)
	}
	// Production publish-bound jobs never wait for Raft here. The scheduler's
	// single renewal worker refreshes authorization; expired jobs wait there.
	return d.hub.DeliveryPermitted()
}

func needsPreparationBarrier(states map[string]*raft.DeliveryState) bool {
	for _, state := range states {
		if state != nil && !state.PublishBound {
			return true
		}
	}
	return false
}

// readPayload loads the message and its receipt in one storage read.
func (d *Dispatcher) readPayload(key []byte, stage string) (cachedPayload, error) {
	value, closer, err := d.db.Get(key)
	if err != nil {
		return cachedPayload{}, err
	}
	defer closer.Close() //nolint:errcheck
	return decodePayload(value, stage)
}

// collectScheduledTopic alternates cached chunks with live due scans. Even a
// continuously full cache cannot hide a newly inserted overdue message, a NACK,
// or a failed preparation behind a future scan position. The ordinary cyclic
// scan remains the recovery path for every discarded or failed candidate.
func (d *Dispatcher) collectScheduledTopic(topic string, nowMs int64) deliveryChunk {
	view := d.hub.InterestView(topic)
	if !view.Active {
		d.dropPreload(topic)
		return deliveryChunk{topic: topic}
	}
	if d.preloads == nil {
		d.preloads = make(map[string]*topicPreload)
	}
	p := d.preloads[topic]
	if p == nil || p.epoch != view.Epoch {
		d.dropPreload(topic)
		p = &topicPreload{epoch: view.Epoch, heapShift: candidateHeapShift(d.HeapType)}
		d.preloads[topic] = p
	}
	if !p.scanNext {
		chunk := d.collectPreloaded(topic, p, view, nowMs)
		if len(chunk.items) > 0 {
			p.scanNext = true
			return chunk
		}
	}
	p.scanNext = false
	scanned := d.collectTopic(topic, nowMs)
	d.admitChunk(p, scanned, nil)
	if len(scanned.items) == 0 && d.PreloadLookahead > 0 && d.PreloadMaxMessages > 0 {
		d.preloadTopic(topic, p, view, nowMs)
	}
	return d.collectPreloaded(topic, p, view, nowMs)
}

func (d *Dispatcher) collectPreloaded(topic string, p *topicPreload, view InterestView, nowMs int64) deliveryChunk {
	started := time.Now()
	chunk := deliveryChunk{topic: topic, scanStarted: nowMs, started: started, payloads: make(map[string]cachedPayload), generation: p.valid}
	defer func() {
		observeCollection("preload_ready", started)
		d.observePreload()
	}()
	examined := 0
	var commandSize raft.DeliveryPrepareSizer
	for len(p.items) > 0 && p.items[0].due <= nowMs {
		if examined >= d.Limits.Examined || len(chunk.items) >= d.Limits.Candidates || (examined > 0 && time.Since(started) >= d.Limits.WorkTime) || !d.hub.DeliveryPermitted() {
			break
		}
		candidate := p.items[0]
		item := raft.DeliveryPrepare{Key: append([]byte(nil), candidate.key[:]...), Epoch: view.Epoch, Recipients: view.Recipients}
		if commandSize.SizeWith(item) > d.Limits.Bytes && len(chunk.items) > 0 {
			break // retain this candidate for a subsequent bounded chunk
		}
		p.items.popCandidate(p.heapShift)
		p.removeKey(candidate.key)
		if candidate.ready {
			p.readyCount--
			d.readyCount--
		} else {
			d.preloadCount--
		}
		examined++
		if commandSize.SizeWith(item) > d.Limits.Bytes {
			chunk.unfit = true
			d.logger.Error("delivery interests exceed preparation byte limit", zap.String("topic", topic), zap.Int("limit", d.Limits.Bytes))
			metrics.DeliveryRejectedTotal.WithLabelValues("prepare_bytes").Inc()
			break // retry on bounded backoff with a fresh recipient view
		}
		if _, ready := d.hub.hasReadyOwner(view, item.Key); !ready {
			continue
		}
		commandSize.Add(item)
		source := "preload"
		if candidate.ready {
			source = "scan"
		}
		metrics.DeliveryCandidatesTotal.WithLabelValues(source).Inc()
		chunk.items = append(chunk.items, item)
		chunk.payloads[string(item.Key)] = candidate.payload
		if chunk.oldestDueMs == 0 || candidate.due < chunk.oldestDueMs {
			chunk.oldestDueMs = candidate.due
		}
	}
	p.compact()
	return chunk
}

func (d *Dispatcher) preloadTopic(topic string, p *topicPreload, view InterestView, nowMs int64) bool {
	scanner := d.newDiscoveryScanner()
	loaded, exhausted := scanner.preloadTopic(topic, p, view, nowMs, d.PreloadMaxMessages-d.preloadCount)
	d.preloadCount += loaded
	d.observePreload()
	return exhausted
}

func (d *Dispatcher) dropPreload(topic string) {
	if p := d.preloads[topic]; p != nil {
		if p.repairWatch {
			d.hub.unwatchRepair(utils.TopicHash(topic))
		}
		if p.revisionWatch != nil {
			p.revisionWatch.Close()
		}
		if p.valid != nil {
			p.valid.Store(false)
		}
		for _, candidate := range p.items {
			if candidate.ready {
				d.readyCount--
			} else {
				d.preloadCount--
			}
		}
		p.items = nil
		p.clearKeys()
		p.readyCount = 0
		delete(d.preloads, topic)
	}
	d.observePreload()
}

func (d *Dispatcher) prunePreloads(live map[string]bool) {
	epoch, active := d.hub.DeliveryEpoch()
	for topic, p := range d.preloads {
		if !live[topic] || !active || p.epoch != epoch {
			d.dropPreload(topic)
		}
	}
}

// Only the scheduler accesses preload state. Prometheus scrapes read the gauges,
// never the heap or maps, so collection cannot race with scheduler mutations.
func (d *Dispatcher) observePreload() {
	metrics.DeliveryQueueDepth.WithLabelValues("preload").Set(float64(d.preloadCount))
	capacity := 0
	if d.PreloadLookahead > 0 && d.PreloadMaxMessages > 0 {
		capacity = d.PreloadMaxMessages
	}
	metrics.DeliveryPreloadCapacity.Set(float64(capacity))
}

// releaseReady frees shared due credits when a topic cannot currently assign
// another job. Future entries keep their separate cache allowance. Rewind the
// repair cursor so evicted payloads remain recoverable without waiting for an
// entire forward pass, and fence older cursor results against that rewind.
func (d *Dispatcher) releaseReady(topic string, p *topicPreload) {
	if p.readyCount == 0 {
		return
	}
	kept := p.items[:0]
	for _, candidate := range p.items {
		if candidate.ready {
			p.removeKey(candidate.key)
			d.readyCount--
			p.readyCount--
		} else {
			kept = append(kept, candidate)
		}
	}
	clear(p.items[len(kept):])
	p.items = kept
	p.items.initCandidates(p.heapShift)
	p.compact()
	p.repairGeneration++
	d.forgetCursor(topic)
}

// Discovery has its own slots: preparation/quorum latency never prevents a
// ready heap deadline or another topic's scan from being scheduled. Concurrent
// scans of a topic own disjoint shards and independent cursors.
type discoveryJob struct {
	revision               uint64
	shardRevisions         *storage.TopicRevisionSnapshot
	repairGeneration       uint64
	assigned               map[[utils.EventKeySize]byte]bool // immutable, bounded delivery batch
	topic                  string
	owner                  *topicPreload
	cursor                 scanCursor
	futureAfter            []byte
	futureSlots, dueSlots  int
	shardLane              int
	shards                 *shardScanRange
	examined, bytes        int
	scanSlots              int
	source                 storage.IteratorSource
	now                    int64
	probeLayouts           bool
	tracksRevision         bool
	snapshotRevision       uint64
	eventObservation       *storage.EventObservation
	sharedSnapshot         bool
	tracksSnapshotRevision bool
	payloadAdmission       scanPayloadAdmission
	repairPayload          scanPayloadAdmission
	repairRange            repairRange
	repairSlot             int
}

func (job discoveryJob) laneIdle(lane *shardScanState, dueBucket uint64) bool {
	return job.tracksRevision && lane.generation == job.repairGeneration &&
		lane.cursor.shards.idle(dueBucket, job.revision, job.shardRevisions)
}

// Idle lanes have already had their due turn. A failed layout probe can
// retry even if those lanes have no reason to wake.
func (job discoveryJob) knownLanesIdle(dueBucket uint64) bool {
	for i := range job.owner.shardScans {
		if !job.laneIdle(&job.owner.shardScans[i], dueBucket) {
			return false
		}
	}
	return true
}

type discoveryResult struct {
	futureExhausted bool
	job             discoveryJob
	chunk           deliveryChunk
	future          candidateHeap
	cursor          scanCursor
	after           []byte
	layouts         int
	layoutsFound    bool
	repairContinues bool
}

type discoveryPassState struct {
	owner     *topicPreload
	remaining int
	dueSlots  int
	exclusive bool
}

type deliveryJob struct {
	chunk  deliveryChunk
	owner  *topicPreload
	states map[string]*raft.DeliveryState // non-nil only when resuming prepared work
}

type deliveryResult struct {
	outcome string
	job     deliveryJob
	sent    int
	err     error
	pending bool
}

type permitRenewal struct {
	ok      bool
	elapsed time.Duration
}

func (d *Dispatcher) discover(job discoveryJob) discoveryResult {
	if job.probeLayouts {
		layouts, err := discoverShardLayouts(d.db, utils.TopicHash(job.topic))
		if err != nil {
			d.logger.Warn("delivery shard layout probe failed", zap.Error(err))
		}
		return discoveryResult{job: job, layouts: layouts, layoutsFound: err == nil}
	}
	scanner := d.newDiscoveryScanner()
	scanner.checkPrepareSize = false
	scanner.skipKeys = func(key [utils.EventKeySize]byte) bool { return job.assigned[key] || job.owner.hasKey(key) }
	scanner.shards, scanner.source = job.shards, job.source
	scanner.snapshotRevision, scanner.sharedSnapshot, scanner.tracksSnapshotRevision = job.snapshotRevision, job.sharedSnapshot, job.tracksSnapshotRevision
	scanner.eventObservation = job.eventObservation
	scanner.revision, scanner.tracksRevision = job.revision, job.tracksRevision
	scanner.shardRevisions = job.shardRevisions
	scanner.payload = job.payloadAdmission
	scanner.repairPayload = job.repairPayload
	scanner.repairRange, scanner.repairSlot = job.repairRange, job.repairSlot
	scanner.limits.Candidates = job.dueSlots
	if job.shards != nil {
		scanner.limits.Examined, scanner.limits.Bytes = job.examined, job.bytes
	}
	now := job.now
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	var chunk deliveryChunk
	cursor := &job.cursor
	if job.topic == maintenanceTopic {
		chunk, cursor = scanner.collectMaintenance(cursor)
	} else if job.dueSlots > 0 {
		metrics.DeliveryRepairScansTotal.Inc()
		chunk, cursor = scanner.collectTopic(job.topic, now, cursor)
		if job.payloadAdmission.release != nil {
			job.payloadAdmission.release()
		}
	}
	p := &topicPreload{epoch: job.owner.epoch, after: job.futureAfter, heapShift: job.owner.heapShift}
	// Future scans keep their own key and time allowances. They share the
	// topic pass's remaining payload allowance with due discovery.
	exhausted := false
	if job.topic != maintenanceTopic && job.futureSlots > 0 && d.PreloadLookahead > 0 {
		if job.now == 0 {
			now = time.Now().UnixMilli()
		}
		_, exhausted = scanner.preloadTopic(job.topic, p, d.hub.InterestView(job.topic), now, job.futureSlots)
	}
	job.source = nil
	job.payloadAdmission = scanPayloadAdmission{}
	job.repairPayload = scanPayloadAdmission{}
	return discoveryResult{futureExhausted: exhausted, job: job, chunk: chunk, future: p.items, cursor: *cursor, after: p.after, repairContinues: scanner.repairContinues}
}

// admitCandidate is shared by synchronous adapters and asynchronous discovery.
// A popped candidate is fenced by the per-topic delivery job and Hub recipient
// reservations, not by an unbounded history of previously discovered keys.
func (d *Dispatcher) admitCandidate(p *topicPreload, c preloadCandidate) bool {
	if p.hasKey(c.key) {
		return false
	}
	p.addKey(c.key)
	p.items.pushCandidate(c, p.heapShift)
	if c.ready {
		p.readyCount++
		d.readyCount++
	} else {
		d.preloadCount++
	}
	return true
}

func (d *Dispatcher) admitChunk(p *topicPreload, chunk deliveryChunk, assigned map[[utils.EventKeySize]byte]bool) int {
	admitted := 0
	for _, item := range chunk.items {
		key := [utils.EventKeySize]byte(item.Key)
		if assigned[key] {
			continue
		}
		payload := chunk.payloads[string(item.Key)]
		due := chunk.oldestDueMs
		if payload.message != nil {
			due = payload.message.EnqueuedAtUnixMs + payload.message.DelayMs
		}
		if d.admitCandidate(p, preloadCandidate{key: key, due: due, payload: payload, ready: true}) {
			admitted++
		}
	}
	return admitted
}

func (d *Dispatcher) runInFlightMaintenance(ctx context.Context) {
	expiry := time.NewTicker(10 * time.Millisecond)
	defer expiry.Stop()
	queues := time.NewTicker(100 * time.Millisecond)
	defer queues.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			d.hub.ExpireInFlight(time.Now())
		case <-queues.C:
			d.hub.ObserveQueues()
		}
	}
}

// runPipeline exclusively owns heaps, deduplication, reservations, cursors,
// rotation and timers. Workers perform ALL storage/quorum work and return only
// bounded immutable batches/outcomes. Retry recovery is the cyclic due scan.
func (d *Dispatcher) runPipeline(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	discoveryWorkers := max(1, d.DiscoveryWorkers)
	shardWorkers := min(utils.MaxVirtualShards, max(1, d.ShardWorkers))
	scanCapacity := discoveryWorkers * shardWorkers
	scans := make(chan discoveryResult, discoveryWorkers)
	jobs := make(chan deliveryJob, d.Limits.Workers)
	results := make(chan deliveryResult, d.Limits.Workers)
	renew := make(chan struct{}, 1)
	renewed := make(chan permitRenewal, 1)
	var workers sync.WaitGroup
	workers.Go(func() { d.runInFlightMaintenance(ctx) })
	for range d.Limits.Workers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-jobs:
					if ctx.Err() != nil {
						return
					}
					result := deliveryResult{job: job, outcome: "not-ready"}
					if job.owner.valid != nil && !job.owner.valid.Load() {
						result.outcome = "permission-lost"
					} else if !d.hub.DeliveryPermitted() {
						result.err = errors.New("permission expired before preparation")
						result.outcome = "permission-lost"
						result.pending = true
					} else {
						states := job.states
						var err error
						if states == nil {
							callCtx, stop := context.WithTimeout(ctx, d.Limits.ValidationTimeout)
							states, err = d.prepareChunk(callCtx, job.chunk)
							validationDeadline, _ := callCtx.Deadline()
							job.chunk.validationTime = d.Limits.ValidationTimeout - time.Until(validationDeadline)
							stop()
						}
						result.err = err
						if err != nil {
							result.outcome = "prepare-failed"
						}
						if err == nil {
							if d.authorizePrepared(ctx, states) {
								result.sent = d.deliverChunk(job.chunk, states)
								if result.sent > 0 {
									result.outcome = "queued"
								}
							} else {
								result.outcome = "permission-lost"
								if !needsPreparationBarrier(states) {
									result.pending = true
									result.job.states = states
								}
							}
						}
					}
					metrics.DeliveryWorkerOutcomesTotal.WithLabelValues(result.outcome).Inc()
					// Do not retain payloads in outcome channels after enqueue. Job identity
					// is sufficient to release reservations and reject stale completions.
					if !result.pending {
						result.job.chunk.payloads = nil
						result.job.chunk.items = nil
						result.job.states = nil
					}
					select {
					case results <- result:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-renew:
				started := time.Now()
				ok := d.refreshPermit(ctx)
				select {
				case renewed <- permitRenewal{ok: ok, elapsed: time.Since(started)}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		workers.Wait()
		for topic, p := range d.preloads {
			if p.repairWatch {
				d.hub.unwatchRepair(utils.TopicHash(topic))
			}
			if p.revisionWatch != nil {
				p.revisionWatch.Close()
			}
		}
		for topic := range d.cursors {
			d.forgetCursor(topic)
		}
		d.preloads, d.preloadCount, d.readyCount = nil, 0, 0
		d.cursors = make(map[string]*scanCursor)
		d.observePreload()
		metrics.DeliveryPreloadCapacity.Set(0)
		for _, queue := range []string{"prepare", "discovery", "ready"} {
			metrics.DeliveryQueueDepth.WithLabelValues(queue).Set(0)
		}
		metrics.DeliveryOldestPreparationLatenessMs.Set(0)
	}()
	if d.preloads == nil {
		d.preloads = make(map[string]*topicPreload)
	}
	busy := make(map[string]*topicPreload)
	// Waiting jobs retain their bounded reservation and validated payloads.
	// They occupy no worker and are rechecked at enqueue and actual send.
	pending := make(map[string]deliveryJob)
	scanning := make(map[string]discoveryPassState)
	scanActive := 0
	assigned := make(map[string]map[[utils.EventKeySize]byte]bool)
	nextScan := make(map[string]time.Time)
	retryAfter := make(map[string]time.Time)
	busyDue := make(map[string]int64)
	var maintenance *deliveryChunk
	var maintenanceOwner *topicPreload
	reservedFuture, reservedDue := 0, 0
	var scanYield, scanWaiting string
	// Each topic can retain or reserve at most one batch across all its shard
	// scans. Capacity for the delivery and discovery pools preserves admission
	// for another topic when a worker is idle.
	dueCapacity := max(discoveryWorkers, d.Limits.Workers) * d.Limits.Candidates
	rotation := 0
	permitReady, renewing := false, false
	permitDuration := d.hub.DeliveryReadPermit()
	renewBudget := permitDuration / 2
	var renewAfter time.Time
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	schedule := func() {
		now := time.Now()
		topics := d.hub.ActiveTopics()
		sort.Strings(topics)
		live := make(map[string]bool, len(topics))
		for _, topic := range topics {
			live[topic] = true
		}
		d.prunePreloads(live)
		for topic := range nextScan {
			if topic != maintenanceTopic && !live[topic] {
				delete(nextScan, topic)
				delete(retryAfter, topic)
				d.forgetCursor(topic)
			}
		}
		// Start renewal early enough to overlap observed quorum latency with
		// useful delivery. Its duration is always measured from read start.
		budget := max(renewBudget, min(d.Limits.ValidationTimeout+d.Limits.WorkTime, permitDuration/2))
		if d.hub.PermitNeedsRenewal(budget) {
			if !renewing && !now.Before(renewAfter) {
				renew <- struct{}{}
				renewing = true
				if !d.hub.DeliveryPermitted() {
					permitReady = false
				}
			}
		} else if !renewing {
			permitReady = true
		}
		if !permitReady || !d.hub.DeliveryPermitted() {
			return
		}
		for topic, job := range pending {
			jobs <- job
			delete(pending, topic)
		}
		if d.MaintenanceRecipients != nil {
			topics = append(topics, maintenanceTopic)
		}
		if len(topics) == 0 {
			return
		}
		start := rotation % len(topics)
		if scanYield == "" && scanWaiting != "" {
			for i, topic := range topics {
				if topic == scanWaiting {
					start = i
					break
				}
			}
			scanWaiting = ""
		}
		for offset := 0; offset < len(topics) && (len(busy) < d.Limits.Workers || scanActive < scanCapacity); offset++ {
			topic := topics[(start+offset)%len(topics)]
			var p *topicPreload
			var view InterestView
			if topic == maintenanceTopic {
				if maintenanceOwner == nil {
					maintenanceOwner = &topicPreload{}
				}
				p = maintenanceOwner
			} else {
				view = d.hub.InterestView(topic)
				if !view.Active {
					// The permit may expire after the scheduling check above.
					// Preserve validated work until renewal; prunePreloads fences
					// actual epoch/activation changes independently of the permit.
					continue
				}
				p = d.preloads[topic]
				if p == nil || p.epoch != view.Epoch || p.assignmentEpoch != view.assignmentEpoch {
					d.dropPreload(topic)
					p = &topicPreload{epoch: view.Epoch, assignmentEpoch: view.assignmentEpoch, valid: &atomic.Bool{}, heapShift: candidateHeapShift(d.HeapType), sharded: view.sharded}
					hash := utils.TopicHash(topic)
					p.revisionWatch = watchTopic(d.db, hash)
					if view.standaloneShardScans {
						d.hub.watchRepair(hash)
						p.repairWatch = true
					}
					if p.sharded && p.revisionWatch != nil {
						p.shardRevisions = new(storage.TopicRevisionSnapshot)
					}
					p.valid.Store(true)
					d.preloads[topic] = p
				}
			}
			if busy[topic] == nil && len(busy) < d.Limits.Workers && !now.Before(retryAfter[topic]) {
				var chunk deliveryChunk
				if topic == maintenanceTopic {
					if maintenance != nil {
						chunk = *maintenance
						maintenance = nil
					}
				} else {
					chunk = d.collectPreloaded(topic, p, d.hub.InterestView(topic), now.UnixMilli())
				}
				if chunk.unfit {
					retryAfter[topic] = time.Now().Add(d.interval)
					d.releaseReady(topic, p)
				}
				if len(chunk.items) > 0 {
					busy[topic] = p
					busyDue[topic] = chunk.oldestDueMs
					keys := make(map[[utils.EventKeySize]byte]bool, len(chunk.items))
					for _, item := range chunk.items {
						keys[[utils.EventKeySize]byte(item.Key)] = true
					}
					assigned[topic] = keys
					jobs <- deliveryJob{chunk: chunk, owner: p}
					rotation = (start + offset + 1) % len(topics)
				}
			}
			// Do not repeatedly discover a full queue's rejected batch on each result.
			// Its bounded retry deadline and independent cyclic cursor guarantee repair.
			active := scanning[topic]
			if scanActive >= scanCapacity || now.Before(retryAfter[topic]) || topic == scanYield ||
				(active.remaining > 0 && (active.owner != p || active.exclusive || active.remaining == len(p.shardScans))) {
				continue
			}
			if now.Before(nextScan[topic]) && (!p.repairWatch || len(assigned[topic]) != 0 || !d.hub.hasRepair(utils.TopicHash(topic), nil)) {
				continue
			}
			if topic == maintenanceTopic && (maintenance != nil || busy[topic] != nil) {
				continue
			}
			dueSlots := min(max(0, d.Limits.Candidates-p.readyCount-active.dueSlots), dueCapacity-d.readyCount-reservedDue)
			futureSlots := 0
			if topic != maintenanceTopic && d.PreloadLookahead > 0 {
				futureSlots = min(d.Limits.Candidates, max(0, d.PreloadMaxMessages-d.preloadCount-reservedFuture))
			}
			if dueSlots <= 0 && futureSlots <= 0 {
				continue
			}
			if active.remaining == 0 && len(scanning) >= discoveryWorkers {
				if scanYield == "" {
					// A topic with independent lanes could stay active forever.
					// Let one topic drain its scans to give the waiting topic a turn.
					for name, state := range scanning {
						current := scanning[scanYield].remaining
						if scanYield == "" || state.remaining < current || (state.remaining == current && name < scanYield) {
							scanYield, scanWaiting = name, topic
						}
					}
				}
				continue
			}
			// A busy topic may prefetch one batch, never the entire shared
			// allowance. Already retained entries consume its topic credit.
			var revision uint64
			var tracksRevisions bool
			if topic != maintenanceTopic {
				revision, tracksRevisions = cacheRevision(d.db, p.revisionWatch, nil)
				if p.shardRevisions != nil && p.shardRevisions.Version != revision {
					if active.remaining != 0 {
						// In-flight jobs still read the preceding snapshot.
						p.shardRevisions = new(storage.TopicRevisionSnapshot)
					}
					revision, tracksRevisions = cacheRevision(d.db, p.revisionWatch, p.shardRevisions)
				}
				if p.revision != revision {
					p.revision = revision
					p.futureScanAfter, p.futureScanIdle = time.Time{}, 0
					for i := range p.shardScans {
						p.shardScans[i].futureScanAt, p.shardScans[i].futureIdle = time.Time{}, 0
					}
				}
			}
			if now.Before(p.futureScanAfter) {
				futureSlots = 0
			}
			if dueSlots <= 0 && futureSlots <= 0 {
				continue
			}

			job := discoveryJob{revision: revision, shardRevisions: p.shardRevisions, repairGeneration: p.repairGeneration, assigned: assigned[topic], topic: topic, owner: p,
				cursor: scanCursor{epoch: p.epoch, assignmentEpoch: p.assignmentEpoch}, futureSlots: futureSlots, dueSlots: dueSlots, tracksRevision: tracksRevisions}
			var pass []discoveryJob
			probeNeeded := len(p.shardScans) == 0 || (job.shardRevisions == nil && (!tracksRevisions || p.layoutRevision != revision))
			if p.sharded && probeNeeded && tracksRevisions && active.remaining != 0 && !now.Before(p.layoutProbeAt) && !p.dueBeforeRefresh {
				continue // leave a window for a pending layout probe
			}
			if p.sharded && probeNeeded && active.remaining == 0 && !now.Before(p.layoutProbeAt) &&
				(!p.dueBeforeRefresh || job.knownLanesIdle(utils.CalculateBucket(now.UnixMilli(), d.TimeBucket))) {
				job.probeLayouts = true
				job.dueSlots, job.futureSlots = 0, 0
				pass = []discoveryJob{job}
			} else if len(p.shardScans) > 0 {
				if job.shardRevisions != nil {
					layouts := p.layouts | job.shardRevisions.WrittenLayouts
					if layouts != p.layouts {
						if active.remaining != 0 {
							continue // let the old lane ranges finish before replacing them
						}
						p.planShardScans(view, shardWorkers, layouts)
					}
				}
				job.scanSlots = scanCapacity - scanActive
				job.futureSlots = 0
				pass = d.shardDiscoveryJobs(job, now)
				if job.scanSlots > len(pass) && futureSlots > 0 {
					job.scanSlots -= len(pass)
					job.dueSlots, job.futureSlots = 0, futureSlots
					for _, task := range pass {
						p.shardScans[task.shardLane].scanning = true
					}
					pass = append(pass, d.shardDiscoveryJobs(job, now)...)
				}
			} else if p.sharded {
				continue // retry the unsuccessful layout probe on a later pass
			} else {
				if current := d.cursors[topic]; current != nil {
					job.cursor = *current
				}
				job.futureAfter = p.after
				pass = []discoveryJob{job}
			}
			if len(pass) == 0 {
				continue
			}
			active.owner = p
			active.remaining += len(pass)
			active.exclusive = !p.sharded || pass[0].probeLayouts
			scanActive += len(pass)
			for _, task := range pass {
				if task.shards != nil {
					p.shardScans[task.shardLane].scanning = true
				}
				active.dueSlots += task.dueSlots
				reservedDue += task.dueSlots
				reservedFuture += task.futureSlots
				if task.dueSlots > 0 {
					// Scanning admission prevents another refresh from
					// overtaking the due work queued here.
					p.dueBeforeRefresh = false
				}
			}
			scanning[topic] = active
			// Due jobs publish their results independently. Future jobs get a
			// separate snapshot and admission budget, and never hold up a due result.
			split := 0
			for split < len(pass) && pass[split].dueSlots > 0 {
				split++
			}
			if split == 0 || split == len(pass) {
				workers.Go(func() { d.runDiscoveryPass(ctx, pass, scans) })
			} else {
				workers.Go(func() { d.runDiscoveryPass(ctx, pass[:split], scans) })
				workers.Go(func() { d.runDiscoveryPass(ctx, pass[split:], scans) })
			}
			rotation = (start + offset + 1) % len(topics)
		}
		d.observePreload()
		metrics.DeliveryQueueDepth.WithLabelValues("prepare").Set(float64(len(busy)))
		metrics.DeliveryQueueDepth.WithLabelValues("discovery").Set(float64(scanActive))
		metrics.DeliveryQueueDepth.WithLabelValues("ready").Set(float64(d.readyCount))
		oldest := int64(0)
		for _, due := range busyDue {
			if due > 0 {
				oldest = max(oldest, now.UnixMilli()-due)
			}
		}
		metrics.DeliveryOldestPreparationLatenessMs.Set(float64(oldest))
	}
	schedule()
	for {
		var deadline <-chan time.Time
		if permitReady && len(busy) < d.Limits.Workers && d.hub.DeliveryPermitted() {
			var next time.Time
			for topic, p := range d.preloads {
				if busy[topic] != nil || len(p.items) == 0 {
					continue
				}
				due := time.UnixMilli(p.items[0].due)
				if due.Before(retryAfter[topic]) {
					due = retryAfter[topic]
				}
				if next.IsZero() || due.Before(next) {
					next = due
				}
			}
			if !next.IsZero() {
				timer.Reset(time.Until(next))
				deadline = timer.C
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.wakeCh:
		case <-deadline:
		case renewal := <-renewed:
			renewing = false
			permitReady = renewal.ok
			renewBudget = min(permitDuration-min(d.interval, permitDuration/10), max(permitDuration/2, 2*renewal.elapsed+d.interval))
			if !renewal.ok {
				renewAfter = time.Now().Add(d.interval)
			}
		case result := <-results:
			topic := result.job.chunk.topic
			if result.pending && busy[topic] == result.job.owner {
				pending[topic] = result.job
				break
			}
			if busy[topic] == result.job.owner {
				delete(busy, topic)
				delete(busyDue, topic)
				delete(assigned, topic)
				if result.err != nil || result.sent == 0 {
					retryAfter[topic] = time.Now().Add(d.interval)
					// Backing-off topics cannot strand ready credits while workers are idle.
					d.releaseReady(topic, result.job.owner)
				}
			}
			if result.err != nil {
				d.logger.Warn("delivery preparation failed; cyclic scan will retry", zap.Error(result.err))
			}
		case result := <-scans:
			job := result.job
			reservedDue -= job.dueSlots
			reservedFuture -= job.futureSlots
			scanActive--
			pass := scanning[job.topic]
			pass.remaining--
			pass.dueSlots -= job.dueSlots
			current := d.preloads[job.topic]
			if job.topic == maintenanceTopic {
				current = maintenanceOwner
			}
			admitted := 0
			planned := false
			if current == job.owner {
				if job.shards != nil {
					current.shardScans[job.shardLane].scanning = false
				}
				if job.probeLayouts {
					current.layoutProbeAt = time.Now().Add(d.interval)
					if result.layoutsFound {
						view := d.hub.InterestView(job.topic)
						if view.Active && view.Epoch == current.epoch && view.assignmentEpoch == current.assignmentEpoch {
							current.layoutRevision = job.revision
							current.planShardScans(view, shardWorkers, result.layouts)
							planned = true
						}
					}
					current.dueBeforeRefresh = len(current.shardScans) > 0
				}
				if job.dueSlots > 0 && current.repairGeneration == job.repairGeneration {
					if job.shards == nil {
						d.cursors[job.topic] = &result.cursor
					} else {
						lane := &current.shardScans[job.shardLane]
						lane.cursor, lane.generation = result.cursor, job.repairGeneration
					}
				}
				if job.topic == maintenanceTopic {
					if len(result.chunk.items) > 0 {
						maintenance = &result.chunk
						admitted = len(result.chunk.items)
					}
				} else {
					if job.futureSlots > 0 {
						revision, _ := cacheRevision(d.db, current.revisionWatch, nil)
						backoff := job.tracksRevision && d.PreloadScanIdleMaxInterval > 0 && job.revision == revision && result.futureExhausted && len(result.future) == 0
						d.recordFutureScan(current, result, backoff)
						if job.shards != nil && !backoff && len(result.future) == 0 {
							current.shardScans[job.shardLane].futureScanAt = time.Now().Add(d.interval)
						}
					}
					if !time.Now().Before(retryAfter[job.topic]) {
						admitted += d.admitChunk(current, result.chunk, assigned[job.topic])
					} else if len(result.chunk.items) > 0 {
						// A scan dispatched before failure can finish while the topic is
						// backing off. Release its reservation and preserve repair.
						current.repairGeneration++
						d.forgetCursor(job.topic)
					}
					for _, candidate := range result.future {
						if !assigned[job.topic][candidate.key] {
							if d.admitCandidate(current, candidate) {
								admitted++
							}
						}
					}
				}
				if job.shards != nil && job.dueSlots > 0 {
					lane := &current.shardScans[job.shardLane]
					lane.dueScanAt = time.Time{}
					if admitted == 0 && !result.repairContinues {
						lane.dueScanAt = time.Now().Add(d.interval)
					}
				}
			}
			if pass.remaining == 0 {
				delete(scanning, job.topic)
				if scanYield == job.topic {
					scanYield = ""
				}
			} else {
				scanning[job.topic] = pass
			}
			if job.shards == nil {
				nextScan[job.topic] = time.Time{}
				if !planned && admitted == 0 && !result.repairContinues {
					nextScan[job.topic] = time.Now().Add(d.interval)
				}
			}
		}
		schedule()
	}
}

// Reserve a lane for due work first. Rotate that priority separately from
// the scan order used to fill the remaining lanes.
func (d *Dispatcher) shardDiscoveryJobs(base discoveryJob, now time.Time) []discoveryJob {
	p := base.owner
	lanes := p.shardScans
	parallel := min(len(lanes), max(base.dueSlots, base.futureSlots), d.Limits.Examined, d.Limits.Bytes)
	if base.scanSlots > 0 {
		parallel = min(parallel, base.scanSlots)
	}
	if parallel <= 0 {
		return nil
	}
	type selectedLane struct {
		index       int
		due, future bool
	}
	selected := make([]selectedLane, parallel)
	n, dueLanes, futureLanes := 0, 0, 0
	dueBucket := utils.CalculateBucket(now.UnixMilli(), d.TimeBucket)
	var hash uint64
	checkRepair := p.repairWatch && len(base.assigned) == 0
	if checkRepair {
		hash = utils.TopicHash(base.topic)
		checkRepair = d.hub.hasRepair(hash, nil)
	}
	dueReady := func(lane *shardScanState) bool {
		repair := checkRepair && d.hub.hasRepair(hash, lane.rangeKeys.slots)
		return repair || (!now.Before(lane.dueScanAt) && !base.laneIdle(lane, dueBucket))
	}
	lead := -1
	if base.dueSlots > 0 {
		var oldest repairRange
		oldestSlot := 0
		oldestBucket := noDueBucket
		for offset := range lanes {
			index := (p.nextDueShardScan + offset) % len(lanes)
			lane := &lanes[index]
			if lane.scanning {
				continue
			}
			ready := dueReady(lane)
			if lead == -1 && ready {
				lead = index
			}
			if !p.repairWatch {
				if lead != -1 {
					break
				}
				continue
			}
			if !ready || lane.cursor.shards == nil {
				continue
			}
			scan := lane.cursor.shards
			if n := len(scan.repairPending); n > 0 {
				due := scan.state[scan.repairPending[n-1]].repairBucket
				if due < oldestBucket {
					lead, oldestBucket, oldestSlot = index, due, 0
				}
			}
			if scan.repairTargetSlot != 0 {
				after := scan.repairTarget.after
				if len(after) > utils.EventKeySize {
					after = after[:utils.EventKeySize]
				}
				_, due, _, err := utils.ParseEventKey(after)
				if err == nil && due < oldestBucket {
					lead, oldestBucket, oldestSlot = index, due, 0
				}
			} else if checkRepair {
				pending, slot := d.hub.oldestRepair(hash, lane.rangeKeys.slots, scan.repairSweepStarted, false)
				if slot == 0 {
					continue
				}
				_, due, _, _ := utils.ParseEventKey(pending.first[:])
				if due <= dueBucket && (due < oldestBucket || (due == oldestBucket && oldestSlot != 0 && repairBefore(pending, slot, oldest, oldestSlot))) {
					lead, oldestBucket, oldestSlot, oldest = index, due, slot, pending
				}
			}
		}
		if lead >= 0 {
			future := base.futureSlots > 0 && !now.Before(lanes[lead].futureScanAt)
			selected[0] = selectedLane{index: lead, due: true, future: future}
			n, dueLanes = 1, 1
			if future {
				futureLanes = 1
			}
			p.nextDueShardScan = (lead + 1) % len(lanes)
		}
	}
	start := p.nextShardScan
	p.nextShardScan = (start + 1) % len(lanes)
	for attempts := 0; attempts < len(lanes) && n < parallel; attempts++ {
		index := (start + attempts) % len(lanes)
		if index == lead {
			continue
		}
		lane := &lanes[index]
		if lane.scanning {
			continue
		}
		due := dueLanes < base.dueSlots && dueReady(lane)
		futureReady := futureLanes < base.futureSlots && !now.Before(lane.futureScanAt)
		if !due && !futureReady {
			continue
		}
		selected[n] = selectedLane{index: index, due: due, future: futureReady}
		n++
		if due {
			dueLanes++
		}
		if futureReady {
			futureLanes++
		}
	}
	jobs := make([]discoveryJob, 0, n)
	dueIndex, futureIndex := 0, 0
	for _, slot := range selected[:n] {
		lane := &lanes[slot.index]
		job := base
		job.shardLane, job.shards = slot.index, &lane.rangeKeys
		job.dueSlots, job.futureSlots = 0, 0
		if slot.due {
			job.dueSlots = splitScanBudget(base.dueSlots, dueIndex, dueLanes)
			dueIndex++
		}
		if slot.future {
			job.futureSlots = splitScanBudget(base.futureSlots, futureIndex, futureLanes)
			futureIndex++
		}
		// Older scans can still be running in other lanes.
		job.examined = max(1, splitScanBudget(d.Limits.Examined, slot.index, len(lanes)))
		job.bytes = max(1, splitScanBudget(d.Limits.Bytes, slot.index, len(lanes)))
		if lane.generation == p.repairGeneration && lane.cursor.epoch == p.epoch {
			job.cursor = lane.cursor
		} else if prior := lane.cursor.shards; prior != nil {
			// Retry rewinds the shard positions without resetting which shard
			// gets the next turn.
			job.cursor.shards = &shardedDueScan{shards: prior.shards, next: prior.next, state: make(map[int]shardDueState)}
		}
		job.futureAfter = lane.futureAfter
		jobs = append(jobs, job)
	}
	return jobs
}

// Each scan reports independently. Jobs started together may share a snapshot,
// which stays open until the last iterator in that group has closed.
func (d *Dispatcher) runDiscoveryPass(ctx context.Context, jobs []discoveryJob, results chan<- discoveryResult) {
	payloadLimit := d.Limits.Bytes
	if jobs[0].shards != nil {
		payloadLimit = 0
		for _, job := range jobs {
			payloadLimit += job.bytes
		}
	}
	// Take at most one notification per lane before opening the snapshot.
	// Writes committed while this pass runs stay queued for a fresh view.
	if jobs[0].owner.repairWatch && ctx.Err() == nil {
		hash := utils.TopicHash(jobs[0].topic)
		repairBudget := &scanPayloadBudget{limit: int64(max(1, payloadLimit/2))}
		repairBudget.remaining.Store(repairBudget.limit)
		for i := range jobs {
			job := &jobs[i]
			if job.shards == nil || job.dueSlots == 0 {
				continue
			}
			job.repairPayload = scanPayloadAdmission{budget: repairBudget, ctx: ctx}
			// An immediate NACK can arrive while the key still belongs to the
			// delivery job. Let that job release its assignment before repair.
			if scan := job.cursor.shards; scan != nil && scan.repairTargetSlot == 0 && len(job.assigned) == 0 {
				job.repairRange, job.repairSlot = d.hub.takeRepair(hash, job.shards.slots, scan.repairSweepStarted)
			}
		}
	}
	var source storage.IteratorSource = d.db
	snapshots, canShareSnapshot := d.db.(storage.IteratorSnapshotter)
	sharedSnapshot := len(jobs) > 1 && canShareSnapshot
	var observation *storage.EventObservation
	var revision uint64
	var tracked bool
	if sharedSnapshot {
		observation, revision, tracked = beginEventObservation(d.db)
		if observation != nil {
			defer observation.Close()
		}
		snapshot := snapshots.NewIteratorSnapshot()
		defer func() {
			if err := snapshot.Close(); err != nil {
				d.logger.Warn("closing discovery snapshot failed", zap.Error(err))
			}
		}()
		source = snapshot
	}
	var now int64
	if len(jobs) > 1 {
		now = time.Now().UnixMilli()
	}
	budget := &scanPayloadBudget{limit: int64(payloadLimit)}
	budget.remaining.Store(budget.limit)
	lead := scanPayloadAdmission{budget: budget, ctx: ctx}
	follower := lead
	if len(jobs) > 1 {
		first := make(chan struct{})
		lead.release = sync.OnceFunc(func() { close(first) })
		follower.wait = first
	}
	run := func(job discoveryJob, admission scanPayloadAdmission) {
		if admission.release != nil {
			defer admission.release()
		}
		if ctx.Err() != nil {
			return
		}
		// A separate read transaction can block another lane from opening
		// its iterator when bbolt needs to remap. Wait before opening it.
		if !sharedSnapshot && !admission.awaitTurn() {
			return
		}
		job.snapshotRevision, job.sharedSnapshot, job.tracksSnapshotRevision = revision, sharedSnapshot, tracked
		job.eventObservation = observation
		job.source, job.now = source, now
		job.payloadAdmission = admission
		result := d.discover(job)
		if admission.release != nil {
			admission.release()
		}
		select {
		case results <- result:
		case <-ctx.Done():
		}
	}
	var running sync.WaitGroup
	for _, job := range jobs[1:] {
		running.Go(func() { run(job, follower) })
	}
	run(jobs[0], lead)
	running.Wait()
}

func (d *Dispatcher) recordFutureScan(p *topicPreload, result discoveryResult, backoff bool) {
	after, next, idle := &p.after, &p.futureScanAfter, &p.futureScanIdle
	if result.job.shards != nil {
		lane := &p.shardScans[result.job.shardLane]
		after, next, idle = &lane.futureAfter, &lane.futureScanAt, &lane.futureIdle
	}
	*after = result.after
	if !backoff {
		*next, *idle = time.Time{}, 0
		return
	}
	limit := max(d.interval, d.PreloadScanIdleMaxInterval)
	delay := min(limit, max(d.interval, *idle))
	*idle = delay + min(delay, limit-delay)
	*next = time.Now().Add(*idle)
}
