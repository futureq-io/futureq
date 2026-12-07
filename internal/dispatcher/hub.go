package dispatcher

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"iter"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futureq-io/futureq/internal/metrics"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/repository"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/futureq/pkg/utils"
	pb "github.com/futureq-io/protocol/proto/go"
	"go.uber.org/zap"
)

// ─── Dispatch Strategy ───────────────────────────────────────────────────────

// DispatchStrategy selects one consumer from a group to receive a message.
// Implementations must be safe for concurrent use.
type DispatchStrategy interface {
	// Select returns the consumer that should receive the message, or nil if
	// no consumer is available. The candidates slice is a snapshot — safe to
	// read without holding locks.
	Select(candidates []*ConsumerEntry, msg *pb.QueueMessage) *ConsumerEntry
}

// RoundRobinStrategy dispatches messages to consumers in rotating order.
type RoundRobinStrategy struct {
	mu   sync.Mutex
	next map[string]uint64 // groupKey → next index
}

// NewRoundRobinStrategy returns a RoundRobinStrategy.
func NewRoundRobinStrategy() *RoundRobinStrategy {
	return &RoundRobinStrategy{
		next: make(map[string]uint64),
	}
}

// Select picks the next consumer in round-robin order for the given group.
func (s *RoundRobinStrategy) Select(candidates []*ConsumerEntry, _ *pb.QueueMessage) *ConsumerEntry {
	if len(candidates) == 0 {
		return nil
	}

	// Use the first candidate's group key for the round-robin counter.
	groupKey := candidates[0].GroupKey()

	s.mu.Lock()
	idx := s.next[groupKey]
	// Keep a monotonic cursor so a changed group size immediately uses the
	// new modulus instead of restarting at a stale wrapped position.
	s.next[groupKey] = idx + 1
	s.mu.Unlock()

	return candidates[idx%uint64(len(candidates))]
}

// ─── Consumer Entry ──────────────────────────────────────────────────────────

// ConsumerEntry holds one consumer's state.
type ConsumerEntry struct {
	ID    string
	Topic string
	Group string
	Ch    chan *pb.QueueMessage
}

// GroupKey returns a canonical key for the consumer's (topic, group) pair.
// Universal consumers (empty group) each get their own unique key so they
// never compete with each other.
func (c *ConsumerEntry) GroupKey() string {
	if c.Group == "" {
		return fmt.Sprintf("%s|__universal__|%s", c.Topic, c.ID)
	}
	return fmt.Sprintf("%s|%s", c.Topic, c.Group)
}

// IsUniversal returns true if this consumer receives every message on the
// topic (no group — fan-out).
func (c *ConsumerEntry) IsUniversal() bool {
	return c.Group == ""
}

// ─── Topic Subscription ─────────────────────────────────────────────────────

// TopicSubscription tracks all consumers for a single topic, organised by
// group. Universal consumers (empty group) are stored individually.
type TopicSubscription struct {
	// groups: groupID → []*ConsumerEntry (competing consumers)
	groups map[string][]*ConsumerEntry

	// universal: consumerID → *ConsumerEntry (fan-out consumers)
	universal map[string]*ConsumerEntry

	// Rebuilt under Hub.mu only when subscriptions change. Published snapshots
	// own their maps/slices and remain immutable across later mutations.
	groupsView    map[string][]*ConsumerEntry
	universalView []*ConsumerEntry
	assignment    atomic.Pointer[topicAssignment]
	assignmentMu  sync.Mutex
}

// newTopicSubscription returns an empty TopicSubscription.
func newTopicSubscription() *TopicSubscription {
	return &TopicSubscription{
		groups:    make(map[string][]*ConsumerEntry),
		universal: make(map[string]*ConsumerEntry),
	}
}

// add inserts a consumer into the appropriate bucket.
func (ts *TopicSubscription) add(c *ConsumerEntry) {
	defer ts.rebuildSnapshots()
	if c.IsUniversal() {
		ts.universal[c.ID] = c
		return
	}
	ts.groups[c.Group] = append(ts.groups[c.Group], c)
}

// remove deletes a consumer. Returns true if the subscription is now empty.
func (ts *TopicSubscription) remove(c *ConsumerEntry) bool {
	defer ts.rebuildSnapshots()
	if c.IsUniversal() {
		delete(ts.universal, c.ID)
	} else {
		group := ts.groups[c.Group]
		for i, ce := range group {
			if ce.ID == c.ID {
				ts.groups[c.Group] = append(group[:i], group[i+1:]...)
				break
			}
		}
		if len(ts.groups[c.Group]) == 0 {
			delete(ts.groups, c.Group)
		}
	}
	return ts.isEmpty()
}

// isEmpty returns true if no consumers remain on this topic.
func (ts *TopicSubscription) isEmpty() bool {
	return len(ts.groups) == 0 && len(ts.universal) == 0
}

// groupSnapshot returns a snapshot of all groups (non-universal).
func (ts *TopicSubscription) groupSnapshot() map[string][]*ConsumerEntry {
	return ts.groupsView
}

// universalSnapshot returns a snapshot of all universal consumers.
func (ts *TopicSubscription) universalSnapshot() []*ConsumerEntry {
	return ts.universalView
}

func (ts *TopicSubscription) rebuildSnapshots() {
	ts.assignment.Store(nil)
	groups := make(map[string][]*ConsumerEntry, len(ts.groups))
	for id, consumers := range ts.groups {
		groups[id] = append([]*ConsumerEntry(nil), consumers...)
	}
	universal := make([]*ConsumerEntry, 0, len(ts.universal))
	for _, consumer := range ts.universal {
		universal = append(universal, consumer)
	}
	ts.groupsView, ts.universalView = groups, universal
}

// ─── Hub ─────────────────────────────────────────────────────────────────────

// groupDeliveryKey reserves one logical group delivery across all its members.
// Separate fields avoid collisions between arbitrary topic and group names.
type groupDeliveryKey struct {
	topic string
	group string
	key   string
}

type queuedEvent struct {
	cache   *storage.EventCache
	db      storage.DB
	version *storage.EventVersion
}

type deliveryRecord struct {
	event      *queuedEvent
	message    *pb.QueueMessage
	topic      string
	group      string
	expires    time.Time
	epoch      uint64
	sending    bool // true only after the sender authorizes an actual stream send
	ackPending bool // ACK received, but persistence has not completed
	token      []byte
}

// topicAssignment is immutable after publication. Local registry changes
// discard it, and a metadata epoch or barrier change forces a rebuild.
type topicAssignment struct {
	barrier uint64
	view    InterestView
	groups  map[string]localGroup
}

// Hub manages consumer connections indexed by topic.
//
// Delivery semantics:
//   - Universal consumers (empty group): each receives every message (fan-out).
//   - Grouped consumers: within each group, exactly one consumer receives each
//     message (competing consumers). Different groups each get an independent
//     copy (fan-out across groups).
type Hub struct {
	mu         sync.RWMutex
	registryMu sync.Mutex
	// deliveryMu fences every delivery against a metadata Raft rebalance.
	deliveryMu      sync.RWMutex
	groupMembers    func(topic, group string) []metadata.ConsumerMember
	localReplica    uint64
	distribution    func() metadata.ShardDistribution
	deliveryView    func(string) metadata.TopicDeliveryView
	version         func() (uint64, bool)
	permitEpoch     uint64
	permitUntil     time.Time
	readPermit      time.Duration
	registryEpoch   uint64
	assignmentEpoch uint64
	inFlightTimeout time.Duration

	standaloneShardScans bool

	// topics: topic → *TopicSubscription
	topics map[string]*TopicSubscription

	// byID: consumerID → *ConsumerEntry (fast lookup for unregister)
	byID map[string]*ConsumerEntry

	// inFlightByConsumer: consumerID → [][]byte (keys in-flight to that consumer)
	inFlightByConsumer map[string][][]byte
	inFlightMu         sync.Mutex
	deliveryRecords    map[string]map[string]deliveryRecord
	groupInFlight      map[groupDeliveryKey]string // reservation → consumer ID; guarded by inFlightMu

	strategy DispatchStrategy
	logger   *zap.Logger
	wakeCh   chan struct{}
	// OnNack immediately clears the dispatcher's local in-flight entry.
	OnNack func([]byte)

	repairMu sync.Mutex
	repairs  map[uint64]map[int]repairRange // only topics with an active standalone discovery watch
}

func (h *Hub) watchRepair(hash uint64) {
	h.repairMu.Lock()
	defer h.repairMu.Unlock()
	if h.repairs == nil {
		h.repairs = make(map[uint64]map[int]repairRange)
	}
	h.repairs[hash] = make(map[int]repairRange)
}

func (h *Hub) unwatchRepair(hash uint64) {
	h.repairMu.Lock()
	delete(h.repairs, hash)
	h.repairMu.Unlock()
}

// NotifyRepair coalesces committed writes and released deliveries by topic
// and shard. A range taken by a scanner is independent of later notifications.
func (h *Hub) NotifyRepair(keys ...[]byte) {
	h.repairMu.Lock()
	var marked bool
	var now time.Time
	for _, key := range keys {
		if len(key) != utils.EventKeySize {
			continue
		}
		ranges := h.repairs[binary.BigEndian.Uint64(key[:8])]
		slot := utils.EventShardSlot(key)
		if ranges == nil || slot == 0 {
			continue
		}
		pending, exists := ranges[slot]
		if !exists {
			if now.IsZero() {
				now = time.Now()
			}
			pending = repairRange{first: [utils.EventKeySize]byte(key), last: [utils.EventKeySize]byte(key), queued: now}
		} else {
			if bytes.Compare(key, pending.first[:]) < 0 {
				pending.first = [utils.EventKeySize]byte(key)
			}
			if bytes.Compare(key, pending.last[:]) > 0 {
				pending.last = [utils.EventKeySize]byte(key)
			}
		}
		ranges[slot] = pending
		marked = true
	}
	h.repairMu.Unlock()
	if marked {
		select {
		case h.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (h *Hub) hasRepair(hash uint64, slots shardSlotRanges) bool {
	h.repairMu.Lock()
	defer h.repairMu.Unlock()
	for slot := range h.repairs[hash] {
		if slots == nil || slots.next(slot) == slot {
			return true
		}
	}
	return false
}

// Take the range with the oldest due bucket that was queued before the current sweep.
func (h *Hub) takeRepair(hash uint64, slots shardSlotRanges, before time.Time) (repairRange, int) {
	return h.oldestRepair(hash, slots, before, true)
}

func (h *Hub) oldestRepair(hash uint64, slots shardSlotRanges, before time.Time, take bool) (repairRange, int) {
	h.repairMu.Lock()
	defer h.repairMu.Unlock()
	ranges := h.repairs[hash]
	var oldest repairRange
	var chosen int
	for slot, pending := range ranges {
		if slots.next(slot) != slot || (!before.IsZero() && pending.queued.After(before)) {
			continue
		}
		if chosen == 0 || repairBefore(pending, slot, oldest, chosen) {
			oldest, chosen = pending, slot
		}
	}
	if take {
		delete(ranges, chosen)
	}
	return oldest, chosen
}

func repairBefore(a repairRange, aSlot int, b repairRange, bSlot int) bool {
	_, aDue, _, _ := utils.ParseEventKey(a.first[:])
	_, bDue, _, _ := utils.ParseEventKey(b.first[:])
	if aDue != bDue {
		return aDue < bDue
	}
	if !a.queued.Equal(b.queued) {
		return a.queued.Before(b.queued)
	}
	return aSlot < bSlot
}

// WithConsumerRegistry serializes local registration proposals and stale-ID
// reconciliation so an old snapshot cannot erase a newly added consumer.
func (h *Hub) WithConsumerRegistry(apply func() error) error {
	h.registryMu.Lock()
	defer h.registryMu.Unlock()
	return apply()
}

// SetGroupMembership switches grouped delivery to the metadata Raft view.
// Call before starting the dispatcher or accepting streams.
func (h *Hub) SetGroupMembership(source func(topic, group string) []metadata.ConsumerMember) {
	h.deliveryMu.Lock()
	h.groupMembers = source
	h.assignmentEpoch++
	h.deliveryMu.Unlock()
}

// SetLocalReplica enables virtual-shard discovery on a clustered hub, even
// when the producer's current configuration writes another layout.
func (h *Hub) SetLocalReplica(nodeID uint64) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.localReplica = nodeID
	h.assignmentEpoch++
}

// EnableStandaloneShardScans lets local consumers read all virtual shards.
func (h *Hub) EnableStandaloneShardScans() {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.standaloneShardScans = true
	h.assignmentEpoch++
}

// SetShardDistribution installs the committed policy source alongside the
// membership source. The metadata barrier excludes updates during delivery.
func (h *Hub) SetShardDistribution(source func() metadata.ShardDistribution) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.distribution = source
	h.assignmentEpoch++
}

func (h *Hub) shardDistribution() metadata.ShardDistribution {
	if h.localReplica == 0 || h.distribution == nil {
		return metadata.ShardDistributionConsumerCount
	}
	return h.distribution()
}

// WithRebalanceBarrier waits for active local sends, then applies a Raft
// membership change while new sends are excluded.
func (h *Hub) WithRebalanceBarrier(apply func()) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.permitUntil = time.Time{}
	apply()
}

// WithConsumerBarrier excludes sends while metadata is applied, revoking the
// permit only when ownership/activation changed (or a snapshot was restored).
func (h *Hub) WithConsumerBarrier(apply func() bool) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	if apply() {
		h.permitUntil = time.Time{}
		h.assignmentEpoch++
	}
}

// LocalConsumerIDs returns the subscriptions to retain when reconciling a
// restarted node's stale group members in metadata Raft.
func (h *Hub) LocalConsumerIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ids := make([]string, 0, len(h.byID))
	for id := range h.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// NewHub constructs a Hub. wakeCh is signalled when a new consumer connects,
// causing the dispatcher to immediately scan for due messages.
func NewHub(strategy DispatchStrategy, logger *zap.Logger, wakeCh chan struct{}) *Hub {
	return &Hub{
		topics:             make(map[string]*TopicSubscription),
		byID:               make(map[string]*ConsumerEntry),
		inFlightByConsumer: make(map[string][][]byte),
		deliveryRecords:    make(map[string]map[string]deliveryRecord),
		groupInFlight:      make(map[groupDeliveryKey]string),
		inFlightTimeout:    5 * time.Second,
		readPermit:         ConsumerReadPermit,
		strategy:           strategy,
		logger:             logger.Named("hub"),
		wakeCh:             wakeCh,
	}
}

// Register adds a consumer to the Hub under the given topic and group.
// An empty groupID registers a universal (fan-out) consumer.
func (h *Hub) Register(id, topic, groupID string, ch chan *pb.QueueMessage) {
	entry := &ConsumerEntry{
		ID:    id,
		Topic: topic,
		Group: groupID,
		Ch:    ch,
	}

	h.mu.Lock()
	if h.topics[topic] == nil {
		h.topics[topic] = newTopicSubscription()
	}
	h.topics[topic].add(entry)
	h.byID[id] = entry
	h.registryEpoch++
	h.mu.Unlock()

	h.logger.Info("consumer registered",
		zap.String("id", id),
		zap.String("topic", topic),
		zap.String("group", groupID),
		zap.Bool("universal", entry.IsUniversal()),
	)

	// Wake the dispatcher loop immediately.
	select {
	case h.wakeCh <- struct{}{}:
	default:
	}
}

// Unregister removes a consumer from the Hub and deletes its in-flight keys.
func (h *Hub) Unregister(id string) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.mu.Lock()
	entry, ok := h.byID[id]
	if !ok {
		h.mu.Unlock()
		return
	}

	if sub, exists := h.topics[entry.Topic]; exists {
		if sub.remove(entry) {
			delete(h.topics, entry.Topic)
		}
	}
	delete(h.byID, id)
	h.registryEpoch++
	h.mu.Unlock()

	h.logger.Info("consumer unregistered",
		zap.String("id", id),
		zap.String("topic", entry.Topic),
		zap.String("group", entry.Group),
	)

	// Delete in-flight keys for this consumer.
	h.inFlightMu.Lock()
	delete(h.inFlightByConsumer, id)
	for key := range h.deliveryRecords[id] {
		h.removeDeliveryRecordLocked(id, key)
	}
	delete(h.deliveryRecords, id)
	h.inFlightMu.Unlock()
}

// DispatchToTopic sends a message to all eligible consumers on a topic.
// For each group, the strategy selects one consumer. Universal consumers each
// receive a copy. Returns the group IDs the message was successfully sent to
// (universal consumers are reported with an empty group id).
func (h *Hub) DispatchToTopic(topic string, msg *pb.QueueMessage, deliveryTag []byte) []string {
	return h.DispatchPrepared(topic, msg, deliveryTag, nil)
}

// DispatchPrepared skips interests already completed in the durable manifest.
// A nil manifest retains the Hub's direct-use behavior for callers without a ledger.
func (h *Hub) DispatchPrepared(topic string, msg *pb.QueueMessage, deliveryTag []byte, manifest *raft.DeliveryState) []string {
	return h.dispatchPrepared(topic, msg, deliveryTag, manifest, nil)
}

func (h *Hub) dispatchPrepared(topic string, msg *pb.QueueMessage, deliveryTag []byte, manifest *raft.DeliveryState, event *queuedEvent) []string {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		metrics.DeliveryRejectedTotal.WithLabelValues("permit").Inc()
		return nil
	}
	if manifest != nil && !manifest.PublishBound && h.version != nil && manifest.Epoch != h.permitEpoch {
		metrics.DeliveryRejectedTotal.WithLabelValues("epoch").Inc()
		return nil
	}
	if time.Now().UnixMilli() < msg.EnqueuedAtUnixMs+msg.DelayMs {
		metrics.DeliveryRejectedTotal.WithLabelValues("not_due").Inc()
		return nil
	}
	h.mu.RLock()
	sub, ok := h.topics[topic]
	if !ok {
		h.mu.RUnlock()
		return nil
	}

	// Snapshot groups and universal consumers while holding the lock.
	groups := sub.groupSnapshot()
	universal := sub.universalSnapshot()
	var assignment *topicAssignment
	if h.groupMembers != nil && h.deliveryView != nil && h.version != nil {
		assignment = h.topicAssignmentLocked(topic, sub)
		if assignment == nil {
			h.mu.RUnlock()
			return nil
		}
	}
	h.mu.RUnlock()

	sentTo := make([]string, 0, len(groups)+len(universal))
	slot := utils.EventShardSlot(deliveryTag)
	var shardCount int
	if slot != 0 && h.localReplica != 0 {
		shardCount = utils.SlotShardCount(slot)
	}
	distribution := metadata.ShardDistributionConsumerCount
	if assignment == nil {
		distribution = h.shardDistribution()
	}

	// Dispatch to each group — strategy picks one consumer per group.
	for gid, consumers := range groups {
		if manifest != nil && !manifest.Ready(metadata.DeliveryRecipient(gid, "")) {
			continue
		}
		var selected *ConsumerEntry
		var eligible []*ConsumerEntry
		if assignment != nil {
			if group, ok := assignment.groups[gid]; ok {
				selected, eligible = h.assignedWorker(group, msg, deliveryTag, slot, shardCount)
			}
		} else if h.groupMembers != nil {
			members := h.groupMembers(topic, gid)
			if len(members) == 0 {
				continue // no committed assignment, or rebalance is pending
			}
			selected, eligible = h.groupWorker(members, consumers, msg, deliveryTag, slot, shardCount, distribution)
		} else {
			selected = h.strategy.Select(consumers, msg)
			eligible = consumers
		}
		if selected != nil && h.trySendGroup(selected, eligible, msg, deliveryTag, event) {
			sentTo = append(sentTo, gid)
		}
	}

	// Dispatch to all universal consumers.
	for _, c := range universal {
		if manifest != nil && !manifest.Ready(metadata.DeliveryRecipient("", c.ID)) {
			continue
		}
		if h.trySend(c, msg, deliveryTag, event) == sendAccepted {
			sentTo = append(sentTo, "")
		}
	}

	return sentTo
}

func (h *Hub) groupWorker(members []metadata.ConsumerMember, consumers []*ConsumerEntry, msg *pb.QueueMessage, key []byte, slot, count int, distribution metadata.ShardDistribution) (*ConsumerEntry, []*ConsumerEntry) {
	if count > 0 || distribution == metadata.ShardDistributionReplicaCount {
		replica := describeReplica(members, h.localReplica, distribution)
		if replica.usesReplicaWorkers(count) {
			if !replica.owns(slot, count, key) {
				return nil, nil
			}
			eligible := replica.localWorkers(members, consumers)
			return h.strategy.Select(eligible, msg), eligible
		}
	}
	return moduloWorker(members, consumers, key), nil
}

func moduloWorker(members []metadata.ConsumerMember, consumers []*ConsumerEntry, key []byte) *ConsumerEntry {
	id := members[deliveryOrdinal(key)%uint64(len(members))].ID
	for _, consumer := range consumers {
		if consumer.ID == id {
			return consumer
		}
	}
	return nil
}

// deliveryOrdinal is the event ID in the topic-first storage key. Using the
// same ordinal on every replica gives a stable modulo assignment.
func deliveryOrdinal(tag []byte) uint64 {
	if len(tag) == utils.EventKeySize {
		return binary.BigEndian.Uint64(tag[utils.EventKeySize-8:])
	}
	h := fnv.New64a()
	_, _ = h.Write(tag)
	return h.Sum64()
}

type sendOutcome uint8

const (
	sendAccepted sendOutcome = iota
	sendAlreadyInFlight
	sendQueueFull
	sendWorkerAtLimit
)

func (h *Hub) trySendGroup(selected *ConsumerEntry, eligible []*ConsumerEntry, msg *pb.QueueMessage, deliveryTag []byte, event *queuedEvent) bool {
	reservation := groupDeliveryKey{topic: selected.Topic, group: selected.Group, key: string(deliveryTag)}
	h.inFlightMu.Lock()
	outcome := h.trySendGroupLocked(selected, eligible, msg, deliveryTag, reservation, event)
	h.inFlightMu.Unlock()
	h.reportSendRejection(selected, outcome)
	return outcome == sendAccepted
}

func (h *Hub) trySendGroupLocked(selected *ConsumerEntry, eligible []*ConsumerEntry, msg *pb.QueueMessage, deliveryTag []byte, reservation groupDeliveryKey, event *queuedEvent) sendOutcome {
	if _, exists := h.groupInFlight[reservation]; exists {
		return sendAlreadyInFlight
	}
	outcome := h.enqueueLocked(selected, msg, deliveryTag, reservation, event)
	if outcome == sendAccepted || outcome == sendAlreadyInFlight || len(eligible) <= 1 {
		return outcome
	}
	// The strategy gets the first attempt. Walk the remaining eligible
	// workers once while holding the reservation lock.
	start := 0
	for i, worker := range eligible {
		if worker == selected {
			start = i + 1
			break
		}
	}
	for offset := range len(eligible) {
		worker := eligible[(start+offset)%len(eligible)]
		if worker == selected {
			continue
		}
		switch result := h.enqueueLocked(worker, msg, deliveryTag, reservation, event); result {
		case sendAccepted, sendAlreadyInFlight:
			return result
		case sendQueueFull:
			outcome = sendQueueFull
		}
	}
	return outcome
}

// trySend delivers to an independent universal recipient.
func (h *Hub) trySend(c *ConsumerEntry, msg *pb.QueueMessage, deliveryTag []byte, event *queuedEvent) sendOutcome {
	reservation := groupDeliveryKey{key: string(deliveryTag)}
	h.inFlightMu.Lock()
	outcome := h.enqueueLocked(c, msg, deliveryTag, reservation, event)
	h.inFlightMu.Unlock()
	h.reportSendRejection(c, outcome)
	return outcome
}

// enqueueLocked publishes the delivery and installs its reservation while
// the caller holds inFlightMu. A group checks that reservation before trying workers.
func (h *Hub) enqueueLocked(c *ConsumerEntry, msg *pb.QueueMessage, deliveryTag []byte, reservation groupDeliveryKey, event *queuedEvent) sendOutcome {
	records := h.deliveryRecords[c.ID]
	// A fast sender with stalled ACKs must not turn a bounded channel into an
	// unbounded retry map. Expiry or ACK releases one of these fixed slots.
	if len(records) >= max(1024, cap(c.Ch)) {
		return sendWorkerAtLimit
	}
	if _, exists := records[reservation.key]; exists {
		return sendAlreadyInFlight
	}
	if capacity := cap(c.Ch); c.Ch == nil || (capacity > 0 && len(c.Ch) == capacity) {
		return sendQueueFull
	}
	// Separate pointers let the sender reject an old queued attempt after a
	// timeout, even if the same key has since been delivered to this stream again.
	queued := &pb.QueueMessage{
		Topic: msg.Topic, Payload: msg.Payload, DeliveryTag: deliveryTag,
		EnqueuedAtUnixMs: msg.EnqueuedAtUnixMs, DelayMs: msg.DelayMs, MaxRetries: msg.MaxRetries,
	}
	// Capture before the channel handoff, but observe only successful enqueues.
	// This excludes time waiting in the sender queue and inside stream.Send.
	queuedAt := time.Now()
	select {
	case c.Ch <- queued:
		metrics.DeliverySenderEnqueueLatenessMs.WithLabelValues(msg.Topic).Observe(float64(queuedAt.UnixNano())/1e6 - float64(msg.EnqueuedAtUnixMs+msg.DelayMs))
		h.inFlightByConsumer[c.ID] = append(h.inFlightByConsumer[c.ID], deliveryTag)
		if records == nil {
			records = make(map[string]deliveryRecord)
			h.deliveryRecords[c.ID] = records
		}
		if event != nil {
			event.version.Retain()
		}
		records[reservation.key] = deliveryRecord{event: event, message: queued, topic: c.Topic, group: c.Group, expires: time.Now().Add(h.inFlightTimeout), epoch: h.permitEpoch}
		if reservation.group != "" {
			h.groupInFlight[reservation] = c.ID
		}
		metrics.MessagesInFlight.WithLabelValues(c.Topic, c.Group).Inc()
		return sendAccepted
	default:
		return sendQueueFull
	}
}

func (h *Hub) reportSendRejection(c *ConsumerEntry, outcome sendOutcome) {
	switch outcome {
	case sendWorkerAtLimit:
		metrics.DeliveryRejectedTotal.WithLabelValues("in_flight_limit").Inc()
	case sendQueueFull:
		metrics.DeliveryRejectedTotal.WithLabelValues("full_queue").Inc()
		if c.Group != "" {
			h.logger.Warn("consumer group saturated, skipping", zap.String("topic", c.Topic), zap.String("group", c.Group))
			return
		}
		h.logger.Warn("consumer channel full, skipping",
			zap.String("consumer_id", c.ID),
			zap.String("topic", c.Topic),
		)
	}
}

// removeDeliveryRecordLocked releases metric accounting exactly once, even if
// timeout, disconnect, ACK persistence, and deletion revisit the same delivery.
// The caller must hold inFlightMu.
func (h *Hub) removeDeliveryRecordLocked(consumerID, key string) {
	if record, exists := h.deliveryRecords[consumerID][key]; exists {
		if record.event != nil {
			record.event.version.Release()
		}
		delete(h.deliveryRecords[consumerID], key)
		if record.group != "" {
			reservation := groupDeliveryKey{topic: record.topic, group: record.group, key: key}
			if h.groupInFlight[reservation] == consumerID {
				delete(h.groupInFlight, reservation)
			}
		}
		metrics.MessagesInFlight.WithLabelValues(record.topic, record.group).Dec()
	}
}

// RemoveInFlightForConsumer removes a specific key from a consumer's in-flight
// tracking. Called when the consumer ACKs or NACKs a message.
func (h *Hub) RemoveInFlightForConsumer(consumerID string, key []byte) bool {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	keys := h.inFlightByConsumer[consumerID]
	for i, k := range keys {
		if bytes.Equal(k, key) {
			h.inFlightByConsumer[consumerID] = append(keys[:i], keys[i+1:]...)
			h.removeDeliveryRecordLocked(consumerID, string(key))
			return true
		}
	}
	return false
}

// HasInFlightForConsumer validates an ACK against a message actually sent on
// this stream, so an arbitrary delivery tag cannot delete another message.
func (h *Hub) HasInFlightForConsumer(consumerID string, key []byte) bool {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	for _, k := range h.inFlightByConsumer[consumerID] {
		if bytes.Equal(k, key) {
			return true
		}
	}
	return false
}

// RemoveDeletedBatch clears tracking when a delete applies or an attempt times out.
func (h *Hub) RemoveDeletedBatch(keys [][]byte) {
	deleted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		deleted[string(key)] = struct{}{}
	}
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	for id, pending := range h.inFlightByConsumer {
		kept := pending[:0]
		for _, key := range pending {
			if _, ok := deleted[string(key)]; !ok {
				kept = append(kept, key)
			} else {
				h.removeDeliveryRecordLocked(id, string(key))
			}
		}
		h.inFlightByConsumer[id] = kept
	}
}

// GroupInFlightCount is the number of deliveries that must finish before this
// replica acknowledges a rebalance freeze.
func (h *Hub) GroupInFlightCount() int {
	h.ExpireInFlight(time.Now())
	h.mu.RLock()
	defer h.mu.RUnlock()
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	count := 0
	for id, entry := range h.byID {
		if entry.Group != "" {
			count += len(h.inFlightByConsumer[id])
		}
	}
	return count
}

// ActiveTopics returns a snapshot of all topics that currently have at least
// one connected consumer.
func (h *Hub) ActiveTopics() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()

	result := make([]string, 0, len(h.topics))
	for topic := range h.topics {
		result = append(result, topic)
	}
	return result
}

// HasConsumers returns true if at least one consumer is currently connected.
func (h *Hub) HasConsumers() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byID) > 0
}

// GroupsForTopic returns a snapshot of all group IDs that have active consumers
// for the given topic. Does not include universal consumers.
func (h *Hub) GroupsForTopic(topic string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	sub, ok := h.topics[topic]
	if !ok {
		return nil
	}
	result := make([]string, 0, len(sub.groups))
	for gid, consumers := range sub.groups {
		if len(consumers) > 0 {
			result = append(result, gid)
		}
	}
	return result
}

// RestoreStandaloneEpoch runs before accepting subscriptions or starting any
// workers. Existing receipts outlive the Hub, so a new process must start above
// their epochs to retire its predecessor's ephemeral universal interests.
func (h *Hub) RestoreStandaloneEpoch(db storage.DB) (err error) {
	iter, err := db.NewIter(nil)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := iter.Close(); err == nil {
			err = closeErr
		}
	}()
	var epoch uint64
	for iter.First(); iter.Valid(); iter.Next() {
		if len(iter.Key()) != utils.EventKeySize {
			continue
		}
		_, receipt, err := repository.SplitStoredEvent(iter.Value())
		if err != nil {
			return fmt.Errorf("read standalone delivery epoch: %w", err)
		}
		if len(receipt) == 0 {
			continue
		}
		receiptEpoch, err := raft.DeliveryStateEpoch(receipt)
		if err != nil {
			return fmt.Errorf("read standalone delivery epoch: %w", err)
		}
		epoch = max(epoch, receiptEpoch)
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if epoch == math.MaxUint64 {
		return fmt.Errorf("standalone delivery epoch exhausted")
	}
	h.mu.Lock()
	h.registryEpoch = max(h.registryEpoch, epoch+1)
	h.mu.Unlock()
	return nil
}

type localGroup struct {
	members   []metadata.ConsumerMember
	consumers []*ConsumerEntry
	local     []*ConsumerEntry
	replica   replicaMembership
}

// InterestView freezes both the local subscriptions and the global assignment
// used to filter a chunk. Queueing still validates the live epoch under the
// rebalance lock; this view is never itself a delivery permit.
type InterestView struct {
	Epoch                uint64
	Active               bool
	Recipients           []string
	groups               []localGroup
	universal            []*ConsumerEntry
	sharded              bool
	standaloneShardScans bool
	assignmentEpoch      uint64
}

func (h *Hub) SetDeliveryView(source func(string) metadata.TopicDeliveryView) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.deliveryView = source
	h.assignmentEpoch++
}

func (h *Hub) InterestView(topic string) InterestView {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		return InterestView{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	sub := h.topics[topic]
	if sub != nil && h.deliveryView != nil && h.version != nil {
		if assignment := h.topicAssignmentLocked(topic, sub); assignment != nil {
			return assignment.view
		}
		return InterestView{}
	}
	view := InterestView{
		Active: true, Epoch: h.registryEpoch, assignmentEpoch: h.assignmentEpoch,
		sharded: h.localReplica != 0 || h.standaloneShardScans, standaloneShardScans: h.standaloneShardScans,
	}
	var global metadata.TopicDeliveryView
	if h.deliveryView != nil {
		global = h.deliveryView(topic)
		if !global.Active || global.Epoch != h.permitEpoch {
			return InterestView{}
		}
		view.Epoch, view.Recipients = global.Epoch, global.Recipients
	} else if h.version != nil {
		view.Epoch = h.permitEpoch
	}
	if sub == nil {
		return view
	}
	distribution := h.shardDistribution()
	for group, consumers := range sub.groupSnapshot() {
		entry := localGroup{consumers: consumers}
		if h.deliveryView != nil {
			entry.members = global.Groups[group]
		} else if h.groupMembers != nil {
			entry.members = h.groupMembers(topic, group)
		}
		// A non-nil membership source must not fall back to local ownership.
		if (h.deliveryView != nil || h.groupMembers != nil) && len(entry.members) == 0 {
			continue
		}
		if h.localReplica != 0 {
			entry.replica = describeReplica(entry.members, h.localReplica, distribution)
			entry.local = entry.replica.localWorkers(entry.members, consumers)
		}
		view.groups = append(view.groups, entry)
		if h.deliveryView == nil {
			view.Recipients = append(view.Recipients, metadata.DeliveryRecipient(group, ""))
		}
	}
	for id, consumer := range sub.universal {
		eligible := h.deliveryView == nil
		for _, member := range global.Groups[""] {
			if member.ID == id {
				eligible = true
				break
			}
		}
		if eligible {
			view.universal = append(view.universal, consumer)
		}
		if h.deliveryView == nil {
			view.Recipients = append(view.Recipients, metadata.DeliveryRecipient("", id))
		}
	}
	return view
}

// localOwners yields one representative of each owned named group, and every
// local universal recipient. A named group shares one in-flight reservation.
func (v InterestView) localOwners(key []byte) iter.Seq[*ConsumerEntry] {
	return func(yield func(*ConsumerEntry) bool) {
		for _, owner := range v.universal {
			if !yield(owner) {
				return
			}
		}
		slot := utils.EventShardSlot(key)
		var shardCount int
		if slot != 0 && v.sharded {
			shardCount = utils.SlotShardCount(slot)
		}
		for _, group := range v.groups {
			if owner := group.owner(slot, shardCount, key); owner != nil && !yield(owner) {
				return
			}
		}
	}
}

func (group localGroup) owner(slot, count int, key []byte) *ConsumerEntry {
	if len(group.members) == 0 {
		if len(group.consumers) > 0 {
			return group.consumers[0]
		}
		return nil
	}
	if group.replica.usesReplicaWorkers(count) {
		if len(group.local) > 0 && group.replica.owns(slot, count, key) {
			return group.local[0]
		}
		return nil
	}
	return moduloWorker(group.members, group.consumers, key)
}

// ownedShardSlots returns the union of local group ranges for the requested layouts.
func (v InterestView) ownedShardSlots(layouts int) shardSlotRanges {
	var owned shardSlotRanges
	allShards := len(v.universal) != 0 || (v.standaloneShardScans && len(v.groups) != 0)
	for count := 1; count <= utils.MaxVirtualShards; count *= 2 {
		if layouts&count == 0 {
			continue
		}
		if allShards {
			owned = append(owned, shardSlotRange{count, 2 * count})
			continue
		}
		for _, group := range v.groups {
			if len(group.local) == 0 {
				continue
			}
			first, end := group.replica.shardRange(count)
			if first < end {
				owned = append(owned, shardSlotRange{count + first, count + end})
			}
		}
	}
	slices.SortFunc(owned, func(a, b shardSlotRange) int { return a.first - b.first })
	merged := owned[:0]
	for _, r := range owned {
		last := len(merged) - 1
		if last >= 0 && r.first <= merged[last].end {
			merged[last].end = max(merged[last].end, r.end)
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

func (v InterestView) hasLocalOwner(key []byte) bool {
	for range v.localOwners(key) {
		return true
	}
	return false
}

func (h *Hub) hasReadyOwner(view InterestView, key []byte) (owned, ready bool) {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	tag := string(key)
	for owner := range view.localOwners(key) {
		owned = true
		if owner.Group != "" {
			reservation := groupDeliveryKey{topic: owner.Topic, group: owner.Group, key: tag}
			if _, exists := h.groupInFlight[reservation]; !exists {
				return true, true
			}
			continue
		}
		if _, exists := h.deliveryRecords[owner.ID][tag]; !exists {
			return true, true
		}
	}
	return owned, false
}

func (h *Hub) DeliveryPermitted() bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	return h.permitted()
}

func (h *Hub) DeliveryEpoch() (uint64, bool) {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if h.version != nil {
		return h.version()
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.registryEpoch, true
}

func (h *Hub) PermitNeedsRenewal(budget time.Duration) bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	return h.version != nil && (!h.permitted() || time.Until(h.permitUntil) <= budget)
}

// BeginSend validates the exact buffered pointer and authorizes the actual
// attempt. ACKs are accepted only after this point. The in-flight drain keeps
// rebalances safe while the network send runs outside these locks.
func (h *Hub) BeginSend(consumerID string, msg *pb.QueueMessage) bool {
	h.inFlightMu.Lock()
	record := h.deliveryRecords[consumerID][string(msg.DeliveryTag)]
	h.inFlightMu.Unlock()
	if record.message != msg {
		return false
	}
	event := record.event
	if event == nil {
		return h.beginSend(consumerID, msg, nil, time.Time{}, nil)
	}
	var allowed bool
	if event.cache.WithCurrent(msg.DeliveryTag, event.version, func() {
		allowed = h.beginSend(consumerID, msg, nil, time.Time{}, nil)
	}) {
		return allowed
	}
	value, version, _, err := event.cache.Load(event.db, msg.DeliveryTag)
	if err != nil {
		return false
	}
	receipt, err := raft.DeliveryStateFromEvent(value)
	if err != nil || !receipt.Ready(metadata.DeliveryRecipient(record.group, consumerID)) {
		return false
	}
	event.cache.WithCurrent(msg.DeliveryTag, version, func() {
		allowed = h.beginSend(consumerID, msg, nil, time.Time{}, version)
	})
	return allowed
}

func (h *Hub) BeginRetrySend(consumerID string, msg *pb.QueueMessage, token []byte, deadline time.Time) bool {
	return h.beginSend(consumerID, msg, token, deadline, nil)
}

// ActivateRetrySend starts the ACK window after durable authorization.
func (h *Hub) ActivateRetrySend(consumerID string, msg *pb.QueueMessage, token []byte, deadline time.Time) bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		return false
	}
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	key := string(msg.DeliveryTag)
	record, exists := h.deliveryRecords[consumerID][key]
	if !exists || record.message != msg || !bytes.Equal(record.token, token) ||
		!time.Now().Before(record.expires) || (h.version != nil && record.epoch != h.permitEpoch) {
		return false
	}
	record.expires = deadline
	h.deliveryRecords[consumerID][key] = record
	return true
}

func (h *Hub) beginSend(consumerID string, msg *pb.QueueMessage, token []byte, deadline time.Time, version *storage.EventVersion) bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		metrics.DeliveryRejectedTotal.WithLabelValues("permit").Inc()
		return false
	}
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	record, exists := h.deliveryRecords[consumerID][string(msg.DeliveryTag)]
	if !exists || record.sending || record.ackPending || record.message != msg || !time.Now().Before(record.expires) || (h.version != nil && record.epoch != h.permitEpoch) {
		return false
	}
	if msg.MaxRetries != nil && (len(token) != raft.AttemptTokenSize || !time.Now().Before(deadline)) {
		return false
	}
	if time.Now().UnixMilli() < msg.EnqueuedAtUnixMs+msg.DelayMs {
		return false
	}
	if version != nil {
		event := *record.event
		version.Retain()
		event.version.Release()
		event.version = version
		record.event = &event
	}
	record.sending = true
	// The queue has its own bounded lifetime. Once a send starts, grant a full
	// ACK window so time buffered behind another send does not shorten it.
	record.expires = time.Now().Add(h.inFlightTimeout)
	if len(token) != 0 {
		record.token = token
		record.expires = deadline
	}
	h.deliveryRecords[consumerID][string(msg.DeliveryTag)] = record
	return true
}

// RejectQueuedAttempt cannot erase a retry with the same key: only the exact
// buffered pointer can remove its record. Wake scanning to revisit the key.
func (h *Hub) RejectQueuedAttempt(consumerID string, msg *pb.QueueMessage) {
	h.inFlightMu.Lock()
	record, exists := h.deliveryRecords[consumerID][string(msg.DeliveryTag)]
	if exists && record.message == msg && !record.sending {
		h.removeDeliveryRecordLocked(consumerID, string(msg.DeliveryTag))
		keys := h.inFlightByConsumer[consumerID]
		for i, key := range keys {
			if string(key) == string(msg.DeliveryTag) {
				h.inFlightByConsumer[consumerID] = append(keys[:i], keys[i+1:]...)
				break
			}
		}
	}
	h.inFlightMu.Unlock()
	select {
	case h.wakeCh <- struct{}{}:
	default:
	}
}

// MarkAcknowledgedSent accepts a successful ACK once, retaining the delivery
// record until persistence completes (or the normal timeout/disconnect).
func (h *Hub) MarkAcknowledgedSent(consumerID string, key []byte) bool {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	record, exists := h.deliveryRecords[consumerID][string(key)]
	if !exists || !record.sending || record.ackPending || record.message.MaxRetries != nil {
		return false
	}
	record.ackPending = true
	h.deliveryRecords[consumerID][string(key)] = record
	return true
}

// RemoveAcknowledgedBatch releases only the recipients whose ACKs committed.
// Other recipients may still need the same payload.
func (h *Hub) RemoveAcknowledgedBatch(acks []raft.DeliveryAck) {
	completed := make(map[string]map[string]bool)
	for _, ack := range acks {
		if completed[ack.Recipient] == nil {
			completed[ack.Recipient] = make(map[string]bool)
		}
		completed[ack.Recipient][string(ack.Key)] = true
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	for id, keys := range h.inFlightByConsumer {
		consumer := h.byID[id]
		if consumer == nil {
			continue
		}
		done := completed[metadata.DeliveryRecipient(consumer.Group, id)]
		if len(done) == 0 {
			continue
		}
		kept := keys[:0]
		for _, key := range keys {
			if done[string(key)] {
				h.removeDeliveryRecordLocked(id, string(key))
			} else {
				kept = append(kept, key)
			}
		}
		h.inFlightByConsumer[id] = kept
	}
}

// AcknowledgeSent releases a sent delivery immediately for a NACK.
func (h *Hub) AcknowledgeSent(consumerID string, key []byte) bool {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	record, exists := h.deliveryRecords[consumerID][string(key)]
	if !exists || !record.sending || record.ackPending || record.message.MaxRetries != nil {
		return false
	}
	h.releaseSentLocked(consumerID, key)
	return true
}

// MarkRetryOutcome accepts only the token associated with the current send.
func (h *Hub) MarkRetryOutcome(consumerID string, key, token []byte) bool {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	record, exists := h.deliveryRecords[consumerID][string(key)]
	if !exists || !record.sending || record.ackPending || !bytes.Equal(record.token, token) || !time.Now().Before(record.expires) {
		return false
	}
	record.ackPending = true
	h.deliveryRecords[consumerID][string(key)] = record
	return true
}

func (h *Hub) ReleaseRetrySend(consumerID string, key, token []byte) {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	if record, exists := h.deliveryRecords[consumerID][string(key)]; exists && bytes.Equal(record.token, token) {
		h.releaseSentLocked(consumerID, key)
	}
}

func (h *Hub) releaseSentLocked(consumerID string, key []byte) {
	h.removeDeliveryRecordLocked(consumerID, string(key))
	keys := h.inFlightByConsumer[consumerID]
	for i, pending := range keys {
		if string(pending) == string(key) {
			h.inFlightByConsumer[consumerID] = append(keys[:i], keys[i+1:]...)
			break
		}
	}
}

func (h *Hub) AttemptTimeout() time.Duration {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	return h.inFlightTimeout
}

func (h *Hub) ObserveQueues() {
	h.mu.RLock()
	depth := 0
	for _, consumer := range h.byID {
		depth += len(consumer.Ch)
	}
	h.mu.RUnlock()
	h.inFlightMu.Lock()
	oldest := int64(0)
	now := time.Now().UnixMilli()
	for _, records := range h.deliveryRecords {
		for _, record := range records {
			if !record.sending {
				late := now - record.message.EnqueuedAtUnixMs - record.message.DelayMs
				if late > oldest {
					oldest = late
				}
			}
		}
	}
	h.inFlightMu.Unlock()
	metrics.DeliveryQueueDepth.WithLabelValues("consumer").Set(float64(depth))
	metrics.DeliveryOldestQueuedLatenessMs.Set(float64(oldest))
}

// DeliveryViewCurrent checks authorization/version without rebuilding membership
// copies per message. DispatchPrepared still checks live subscriptions and fences.
func (h *Hub) DeliveryViewCurrent(topic string, epoch uint64) bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		return false
	}
	if h.version != nil {
		current, active := h.version()
		return active && current == epoch
	}
	if h.deliveryView != nil {
		view := h.deliveryView(topic)
		return view.Active && view.Epoch == epoch
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.registryEpoch == epoch
}

// Both Hub read locks must be held. The topic mutex serializes cold builds
// without making the steady-state lookup contend with other sends.
func (h *Hub) topicAssignmentLocked(topic string, sub *TopicSubscription) *topicAssignment {
	if a := sub.assignment.Load(); a != nil && a.barrier == h.assignmentEpoch && a.view.Epoch == h.permitEpoch {
		return a
	}
	sub.assignmentMu.Lock()
	defer sub.assignmentMu.Unlock()
	if a := sub.assignment.Load(); a != nil && a.barrier == h.assignmentEpoch && a.view.Epoch == h.permitEpoch {
		return a
	}
	global := h.deliveryView(topic)
	if !global.Active || global.Epoch != h.permitEpoch {
		return nil
	}
	groups := sub.groupSnapshot()
	a := &topicAssignment{
		barrier: h.assignmentEpoch,
		view:    InterestView{Active: true, Epoch: global.Epoch, Recipients: global.Recipients, sharded: h.localReplica != 0, assignmentEpoch: h.assignmentEpoch},
		groups:  make(map[string]localGroup, len(groups)),
	}
	distribution := h.shardDistribution()
	for id, consumers := range groups {
		members := global.Groups[id]
		if len(members) == 0 {
			continue
		}
		group := localGroup{members: members, consumers: consumers}
		if a.view.sharded {
			group.replica = describeReplica(members, h.localReplica, distribution)
			group.local = group.replica.localWorkers(members, consumers)
		}
		a.groups[id] = group
		a.view.groups = append(a.view.groups, group)
	}
	for _, member := range global.Groups[""] {
		if consumer := sub.universal[member.ID]; consumer != nil {
			a.view.universal = append(a.view.universal, consumer)
		}
	}
	sub.assignment.Store(a)
	return a
}

func (h *Hub) assignedWorker(group localGroup, msg *pb.QueueMessage, key []byte, slot, count int) (*ConsumerEntry, []*ConsumerEntry) {
	if group.replica.usesReplicaWorkers(count) {
		if !group.replica.owns(slot, count, key) {
			return nil, nil
		}
		return h.strategy.Select(group.local, msg), group.local
	}
	return moduloWorker(group.members, group.consumers, key), nil
}

// SetReadPermit is installed before serving consumers. The same duration must
// be advertised by the metadata service when registering those consumers.
func (h *Hub) SetReadPermit(duration time.Duration) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	if duration > 0 {
		h.readPermit = duration
	}
}

func (h *Hub) DeliveryReadPermit() time.Duration {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	return max(h.readPermit, time.Nanosecond)
}

func (h *Hub) SetDeliveryTimeout(timeout time.Duration) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.inFlightTimeout = timeout
}

func (h *Hub) SetDeliveryFence(version func() (uint64, bool), timeout time.Duration) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	h.version = version
	h.inFlightTimeout = timeout
}

// GrantDeliveryPermit uses the start of the quorum read, never its completion:
// a delayed read response cannot extend an old assignment's authorization.
func (h *Hub) GrantDeliveryPermit(epoch uint64, readStarted time.Time) {
	h.deliveryMu.Lock()
	defer h.deliveryMu.Unlock()
	current, active := h.version()
	if current == epoch && active {
		until := readStarted.Add(h.readPermit)
		if h.permitEpoch == epoch && !until.After(h.permitUntil) {
			return // a slower, older read cannot shorten a newer same-epoch grant
		}
		h.permitEpoch = epoch
		h.permitUntil = until
	}
}

// permitted requires deliveryMu to be held. Minority partitions, delayed
// reads, and newly installed snapshots cannot keep serving stale assignments.
func (h *Hub) permitted() bool {
	if h.version == nil {
		return true
	}
	epoch, active := h.version()
	return active && epoch == h.permitEpoch && time.Now().Before(h.permitUntil)
}

func (h *Hub) CanSend(consumerID string, msg *pb.QueueMessage) bool {
	h.deliveryMu.RLock()
	defer h.deliveryMu.RUnlock()
	if !h.permitted() {
		return false
	}
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()
	record, exists := h.deliveryRecords[consumerID][string(msg.DeliveryTag)]
	return exists && !record.ackPending && record.message == msg && time.Now().Before(record.expires) && (h.version == nil || record.epoch == h.permitEpoch)
}

// ExpireInFlight runs even while dispatch is frozen. Stalled consumers cannot
// hold a rebalance forever, and old buffered sends are rejected by CanSend.
func (h *Hub) ExpireInFlight(now time.Time) {
	h.inFlightMu.Lock()
	var expired [][]byte
	for id, keys := range h.inFlightByConsumer {
		kept := keys[:0]
		for _, key := range keys {
			record, exists := h.deliveryRecords[id][string(key)]
			if exists && now.Before(record.expires) {
				kept = append(kept, key)
			} else {
				h.removeDeliveryRecordLocked(id, string(key))
				if exists {
					expired = append(expired, key)
				}
			}
		}
		h.inFlightByConsumer[id] = kept
	}
	h.inFlightMu.Unlock()
	if len(expired) != 0 {
		h.NotifyRepair(expired...)
	}
}

func (h *Hub) LocalConsumers() []ConsumerEntry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	entries := make([]ConsumerEntry, 0, len(h.byID))
	for _, entry := range h.byID {
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries
}

func (h *Hub) LocalDeliveryRecipients(topic string) (uint64, []string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var recipients []string
	if subscription := h.topics[topic]; subscription != nil {
		for group := range subscription.groups {
			recipients = append(recipients, metadata.DeliveryRecipient(group, ""))
		}
		for id := range subscription.universal {
			recipients = append(recipients, metadata.DeliveryRecipient("", id))
		}
	}
	sort.Strings(recipients)
	return h.registryEpoch, recipients, true
}
