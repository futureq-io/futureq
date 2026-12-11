package dispatcher

import (
	"bytes"
	"sort"
	"strings"
	"time"

	"github.com/futureq-io/futureq/internal/metrics"
	raft "github.com/futureq-io/futureq/internal/raft/event"
	"github.com/futureq-io/futureq/internal/repository"
	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
	deliverypb "github.com/futureq-io/protocol/proto/go/delivery"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// discoveryScanner performs bounded due, future, and receipt scans. The caller
// supplies the cursor and retains ownership of scheduler state.
type discoveryScanner struct {
	db                    storage.DB
	hub                   *Hub
	deleter               *Deleter
	logger                *zap.Logger
	timeBucket            time.Duration
	repairScanInterval    time.Duration
	repairScanWorkBudget  time.Duration
	limits                ScanLimits
	lookahead             time.Duration
	maintenanceRecipients func(string) (uint64, []string, bool)
	checkPrepareSize      bool // synchronous scans also prepare their own batches

	skipKeys               func([utils.EventKeySize]byte) bool
	shards                 *shardScanRange
	source                 storage.IteratorSource
	revision               uint64
	shardRevisions         *storage.TopicRevisionSnapshot
	payload                scanPayloadAdmission
	repairPayload          scanPayloadAdmission
	repairRange            repairRange
	repairSlot             int
	repairContinues        bool
	tracksRevision         bool
	snapshotRevision       uint64
	eventObservation       *storage.EventObservation
	sharedSnapshot         bool
	tracksSnapshotRevision bool
}

type scanCursor struct {
	after           []byte
	upper           []byte // fixed exclusive end of this repair pass
	epoch           uint64
	assignmentEpoch uint64
	shards          *shardedDueScan
}

func (c *scanCursor) close() {
	if c != nil && c.shards != nil && c.shards.watch != nil {
		c.shards.watch.Close()
	}
}

// A cursor is strictly a scan position, never a completion watermark. Exhausting
// a fixed snapshot endpoint wraps it to the beginning, revisiting insertions behind
// it, failed proposals/sends, NACKs, and timeout retries. Epoch changes reset it.
// Every examined key consumes work, including remote owners and in-flight keys.
func (s *discoveryScanner) collectTopic(topic string, nowMs int64, cursor *scanCursor) (deliveryChunk, *scanCursor) {
	started := time.Now()
	chunk := deliveryChunk{topic: topic, scanStarted: nowMs, started: started, payloads: make(map[string]cachedPayload)}
	defer func() {
		observeCollection("due_scan", started)
	}()
	view := s.hub.InterestView(topic)
	if !view.Active || !s.shards.matches(view) {
		return chunk, cursor
	}
	if cursor == nil || cursor.epoch != view.Epoch || cursor.assignmentEpoch != view.assignmentEpoch {
		cursor.close()
		cursor = &scanCursor{epoch: view.Epoch, assignmentEpoch: view.assignmentEpoch}
	}
	hash := utils.TopicHash(topic)
	last := utils.CalculateBucket(nowMs, s.timeBucket)
	work := dueScanWork{started: started}
	if view.sharded {
		s.collectShardedDue(topic, hash, last, view, cursor, &chunk, &work)
	} else {
		s.collectDueRange(topic, view, cursor, utils.TopicLowerBound(hash), utils.DueUpperBound(hash, last), &chunk, &work, false)
	}
	return chunk, cursor
}

type dueScanWork struct {
	started         time.Time
	examined, bytes int
	commandSize     raft.DeliveryPrepareSizer
	payloadDeferred bool
	failed          bool
	emptyRange      bool
	trackRepair     bool
	repairBucket    uint64
}

func (s *discoveryScanner) dueScanFull(chunk *deliveryChunk, work *dueScanWork) bool {
	return work.payloadDeferred || s.payload.full() || work.examined >= s.limits.Examined ||
		len(chunk.items) >= s.limits.Candidates || work.bytes >= s.limits.Bytes ||
		(work.examined > 0 && time.Since(work.started) >= s.limits.WorkTime) || !s.hub.DeliveryPermitted()
}

func (s *discoveryScanner) beginObservation() (*storage.EventObservation, uint64, bool) {
	if s.sharedSnapshot {
		return s.eventObservation, s.snapshotRevision, s.tracksSnapshotRevision
	}
	return beginEventObservation(s.db)
}

// collectDueRange scans one shard's due-time window. An empty result from an
// initial position proves that the whole current window is empty.
func (s *discoveryScanner) collectDueRange(topic string, view InterestView, cursor *scanCursor, lower, upper []byte, chunk *deliveryChunk, work *dueScanWork, forward bool) bool {
	if len(cursor.after) != 0 {
		lower = cursor.after
	}
	if len(cursor.upper) != 0 && bytes.Compare(cursor.upper, upper) < 0 {
		upper = cursor.upper
	}
	if bytes.Compare(lower, upper) >= 0 {
		if forward {
			return true
		}
		cursor.after, cursor.upper = nil, nil
		return false
	}
	observation, revision, tracked := s.beginObservation()
	if observation != nil && !s.sharedSnapshot {
		defer observation.Close()
	}
	iter, err := s.discoverySource().NewIter(&storage.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		s.logger.Error("delivery iterator failed", zap.Error(err))
		work.failed = true
		return false
	}
	defer iter.Close() //nolint:errcheck
	initial := len(cursor.upper) == 0 && len(cursor.after) == 0
	if !forward && len(cursor.upper) == 0 {
		if !iter.Last() {
			// Let storage record its empty-range proof for this positioning.
			if iter.Error() == nil {
				iter.First()
			}
			if err := iter.Error(); err != nil {
				s.logger.Error("delivery scan failed", zap.Error(err))
				work.failed = true
				return false
			}
			cursor.after = nil
			return initial
		}
		cursor.upper = append(append([]byte(nil), iter.Key()...), 0)
	}
	startAfter := cursor.after
	valid := iter.First()
	empty := !valid
	work.emptyRange = empty
	if valid && work.trackRepair {
		_, work.repairBucket, _, _ = utils.ParseEventKey(iter.Key())
	}
	for valid {
		// Iterator setup may consume the entire time budget. Examine one key
		// before yielding on time so repeated scans can advance the cursor.
		if s.dueScanFull(chunk, work) {
			break
		}
		key := iter.Key()
		work.examined++
		work.bytes += len(key)
		metrics.DeliveryDiscoveryBytesTotal.Add(float64(len(key)))
		// Appending zero is the inclusive lower bound strictly after this
		// fixed-length event key, without assuming IDs are consecutive.
		cursor.after = append(append([]byte(nil), key...), 0)
		if len(key) != utils.EventKeySize {
			valid = iter.Next()
			continue
		}
		metrics.DeliveryScannedKeysTotal.Inc()
		if s.skipKeys != nil && s.skipKeys([utils.EventKeySize]byte(key)) {
			valid = iter.Next()
			continue
		}
		owned, ready := s.hub.hasReadyOwner(view, key)
		if !owned {
			metrics.DeliveryOwnershipFilteredTotal.Inc()
			valid = iter.Next()
			continue // receipt cleanup has its own bounded maintenance cursor
		}
		if !ready {
			valid = iter.Next()
			continue
		}
		value := iter.Value()
		work.bytes += len(value)
		metrics.DeliveryDiscoveryBytesTotal.Add(float64(len(value)))
		if !s.payload.reserve(len(value)) {
			cursor.after = append(cursor.after[:0], key...)
			work.payloadDeferred = true
			break
		}
		payload, err := cachePayload(value)
		if err != nil {
			s.logger.Error("invalid stored message", zap.Error(err))
			valid = iter.Next()
			continue
		}
		payload.revision, payload.tracked = revision, tracked
		if observation != nil && payload.receipt != nil {
			payload.version = observation.Observe(key, value)
		}
		msg := payload.message
		now := time.Now().UnixMilli()
		if isExpired(msg, now) {
			s.deleter.MarkExpired(key, topic, "dispatcher")
			valid = iter.Next()
			continue
		}
		if now < msg.EnqueuedAtUnixMs+msg.DelayMs {
			// With coarse buckets, later keys may already be due. Standalone
			// repair revisits this key after the forward cursor passes it.
			valid = iter.Next()
			continue
		}
		item := raft.DeliveryPrepare{Key: append([]byte(nil), key...), Epoch: view.Epoch, Recipients: view.Recipients}
		// Discovery only loads owned data. The scheduler captures current
		// recipients and enforces preparation command bytes when selecting due
		// entries; avoid serialising a speculative recipient set twice.
		if s.checkPrepareSize {
			if work.commandSize.SizeWith(item) > s.limits.Bytes {
				// Revisit this item next chunk rather than advancing past a byte
				// boundary. A single oversized interest set is reported explicitly.
				cursor.after = append([]byte(nil), key...)
				if len(chunk.items) == 0 {
					s.logger.Error("delivery interests exceed preparation byte limit", zap.String("topic", topic))
				}
				break
			}
			work.commandSize.Add(item)
		}

		chunk.items = append(chunk.items, item)
		chunk.payloads[string(item.Key)] = payload
		if due := msg.EnqueuedAtUnixMs + msg.DelayMs; chunk.oldestDueMs == 0 || due < chunk.oldestDueMs {
			chunk.oldestDueMs = due
		}
		valid = iter.Next()
	}
	if !forward && !valid {
		cursor.after, cursor.upper = nil, nil
	}
	if err := iter.Error(); err != nil {
		s.logger.Error("delivery scan failed", zap.Error(err))
		work.failed = true
		cursor.after, cursor.upper = nil, nil
		if forward {
			cursor.after = startAfter
		}
		return false
	}
	return forward && empty
}

// Maintenance is independent of local ownership and active topics. It only
// updates existing receipts, so disconnected universal-only topics eventually
// release their payloads without freezing new recipients for remote messages.
func (s *discoveryScanner) collectMaintenance(cursor *scanCursor) (deliveryChunk, *scanCursor) {
	started := time.Now()
	defer func() { observeCollection("maintenance", started) }()
	chunk := deliveryChunk{topic: maintenanceTopic, maintenance: true, scanStarted: started.UnixMilli(), started: started}
	epochNow, activeNow := s.hub.DeliveryEpoch()
	if !activeNow {
		return chunk, cursor
	}
	if cursor == nil {
		cursor = &scanCursor{}
	}
	iter, err := s.db.NewIter(&storage.IterOptions{LowerBound: cursor.after})
	if err != nil {
		return chunk, cursor
	}
	defer iter.Close() //nolint:errcheck
	examined, bytesRead := 0, 0
	var commandSize raft.DeliveryPrepareSizer
	valid := iter.First()
	for valid {
		// Maintenance must also advance when iterator setup exhausts the
		// time budget; permission and size limits still apply to the first key.
		if examined >= s.limits.Examined || len(chunk.items) >= s.limits.Candidates || bytesRead >= s.limits.Bytes || (examined > 0 && time.Since(started) >= s.limits.WorkTime) || !s.hub.DeliveryPermitted() {
			break
		}
		key, value := iter.Key(), iter.Value()
		examined++
		bytesRead += len(key) + len(value)
		cursor.after = append(append([]byte(nil), key...), 0)
		if len(key) != utils.EventKeySize {
			valid = iter.Next()
			continue
		}
		payload, receipt, err := repository.SplitStoredEvent(value)
		if err != nil || len(receipt) == 0 {
			valid = iter.Next()
			continue
		}
		receiptEpoch, err := raft.DeliveryStateEpoch(receipt)
		if err != nil || receiptEpoch >= epochNow {
			valid = iter.Next()
			continue
		}
		state, err := raft.UnmarshalDeliveryState(receipt)
		if err != nil {
			valid = iter.Next()
			continue
		}
		if state.PublishBound {
			pendingUniversal := false
			for _, name := range state.Recipients {
				if strings.HasPrefix(name, "u:") && state.Needs(name) {
					pendingUniversal = true
					break
				}
			}
			if !pendingUniversal {
				valid = iter.Next()
				continue // named groups never need epoch-based receipt writes
			}
		}

		var msg deliverypb.StoredMessageMetadata
		err = proto.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(payload, &msg)
		if err != nil {
			valid = iter.Next()
			continue
		}
		epoch, recipients, active := s.maintenanceRecipients(msg.Topic)
		if active && epoch > receiptEpoch {
			item := raft.DeliveryPrepare{Key: append([]byte(nil), key...), Epoch: epoch, Recipients: recipients}
			if commandSize.SizeWith(item) > s.limits.Bytes {
				cursor.after = append([]byte(nil), key...)
				break
			}
			commandSize.Add(item)
			chunk.items = append(chunk.items, item)
		}
		valid = iter.Next()
	}
	if !valid || iter.Error() != nil {
		cursor.after = nil
	}
	return chunk, cursor
}

// preloadTopic reads only the moving lookahead range, with its own cyclic
// cursor and the existing key/byte/time budgets. Full buffers stop speculative
// reads, while live due scans continue independently. Coarse buckets require
// checking the exact message due time before retaining a candidate. It returns
// true only when the range was exhausted without an iterator error.
func (s *discoveryScanner) preloadTopic(topic string, p *topicPreload, view InterestView, nowMs int64, slots int) (loaded int, exhausted bool) {
	if !view.Active || !s.shards.matches(view) || slots <= 0 {
		return 0, false
	}
	started := time.Now()
	scanned, filtered := 0, 0
	defer func() {
		observeCollection("preload_scan", started)
		metrics.DeliveryPreloadLoadedTotal.Add(float64(loaded))
		metrics.DeliveryPreloadScannedKeysTotal.Add(float64(scanned))
		metrics.DeliveryScannedKeysTotal.Add(float64(scanned))
		metrics.DeliveryOwnershipFilteredTotal.Add(float64(filtered))
	}()
	horizon := nowMs + s.lookahead.Milliseconds()
	if horizon < nowMs { // saturate rather than wrap a very large configured duration
		horizon = int64(^uint64(0) >> 1)
	}
	hash := utils.TopicHash(topic)
	earliest := utils.CalculateBucket(nowMs, s.timeBucket)
	last := utils.CalculateBucket(horizon, s.timeBucket)
	lower := utils.EventKey(earliest, hash, 0)
	if bytes.Compare(p.after, lower) > 0 {
		lower = p.after
	}
	var upper []byte
	if !view.sharded {
		upper = utils.DueUpperBound(hash, last)
	}
	observation, revision, tracked := s.beginObservation()
	if observation != nil && !s.sharedSnapshot {
		defer observation.Close()
	}
	iter, err := openDiscoveryIterator(s.discoverySource(), view, hash, lower, upper, earliest, last, started.Add(s.limits.WorkTime), s.shards)
	if err != nil {
		s.logger.Warn("preload iterator failed", zap.Error(err))
		return 0, false
	}
	defer iter.Close() //nolint:errcheck
	examined, bytesRead := 0, 0
	valid := iter.First()
	for valid {
		if s.payload.full() || loaded >= slots || examined >= s.limits.Examined || bytesRead >= s.limits.Bytes ||
			(examined > 0 && time.Since(started) >= s.limits.WorkTime) || !s.hub.DeliveryPermitted() {
			break
		}
		key := iter.Key()
		examined++
		bytesRead += len(key)
		metrics.DeliveryDiscoveryBytesTotal.Add(float64(len(key)))
		p.after = append(append([]byte(nil), key...), 0)
		if len(key) == utils.EventKeySize {
			scanned++
			if p.hasKey([utils.EventKeySize]byte(key)) || (s.skipKeys != nil && s.skipKeys([utils.EventKeySize]byte(key))) {
				valid = iter.Next()
				continue
			}
			if !view.hasLocalOwner(key) {
				filtered++
				valid = iter.Next()
				continue
			}
			candidate := preloadCandidate{key: [utils.EventKeySize]byte(key)}
			value := iter.Value()
			bytesRead += len(value)
			metrics.DeliveryDiscoveryBytesTotal.Add(float64(len(value)))
			// Reject out-of-window entries without copying payloads or decoding indexes.
			var header deliverypb.StoredMessageMetadata
			if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(value, &header); err != nil {
				valid = iter.Next()
				continue
			}
			due := header.EnqueuedAtUnixMs + header.DelayMs
			if due <= nowMs || due > horizon || isExpired(&header, nowMs) {
				valid = iter.Next()
				continue
			}
			if !s.payload.reserve(len(value)) {
				p.after = append(p.after[:0], key...)
				break
			}
			payload, err := cachePayload(value)
			if err == nil {
				msg := payload.message
				payload.revision, payload.tracked = revision, tracked
				if observation != nil && payload.receipt != nil {
					payload.version = observation.Observe(key, value)
				}
				candidate.payload = payload
				candidate.due = msg.EnqueuedAtUnixMs + msg.DelayMs
				if candidate.due > nowMs && candidate.due <= horizon && !isExpired(msg, nowMs) {
					p.items.pushCandidate(candidate, p.heapShift)
					p.addKey(candidate.key)
					loaded++
				}
			}
		}
		valid = iter.Next()
	}
	if iter.resumeAt != nil {
		p.after = iter.resumeAt
	} else if !valid || iter.Error() != nil {
		p.after = nil
	}
	return loaded, !valid && iter.resumeAt == nil && iter.Error() == nil
}

func (s *discoveryScanner) discoverySource() storage.IteratorSource {
	if s.source != nil {
		return s.source
	}
	return s.db
}

func (s *discoveryScanner) collectShardedDue(topic string, hash, last uint64, view InterestView, cursor *scanCursor, chunk *deliveryChunk, work *dueScanWork) {
	if cursor.shards == nil {
		cursor.shards = &shardedDueScan{state: make(map[int]shardDueState)}
		if s.source == nil {
			cursor.shards.watch = watchTopic(s.db, hash)
			if cursor.shards.watch != nil {
				cursor.shards.revisions = new(storage.TopicRevisionSnapshot)
			}
		}
	}
	scan := cursor.shards
	revision, tracked, shards := s.revision, s.tracksRevision, s.shardRevisions
	if s.source == nil {
		revision, tracked = cacheRevision(s.db, scan.watch, scan.revisions)
		shards = scan.revisions
	}
	if s.shards == nil {
		layouts := scan.layouts
		if scan.shards == nil || (shards == nil && (!tracked || scan.layoutRev != revision)) {
			var err error
			layouts, err = discoverShardLayouts(s.discoverySource(), hash)
			if err != nil {
				s.logger.Warn("delivery shard layout probe failed", zap.Error(err))
				return
			}
		}
		if shards != nil {
			layouts |= shards.WrittenLayouts
		}
		if scan.shards == nil || layouts != scan.layouts {
			scan.shards = dueShardOrder(&splitShardScans(view, 1, layouts)[0].rangeKeys)
			scan.next, scan.idleUntil = 0, 0
		}
		scan.layouts, scan.layoutRev = layouts, revision
	} else if scan.shards == nil {
		scan.shards = dueShardOrder(s.shards)
	}
	if s.repairSlot == 0 && tracked && scan.idle(last, revision, shards) {
		return
	}
	if view.standaloneShardScans {
		s.collectStandaloneDue(topic, hash, last, view, scan, revision, shards, tracked, chunk, work)
		return
	}

	first := scan.shards.next(0)
	start := scan.shards.next(scan.next)
	if start < 0 {
		start = first
	}
	idleUntil := noDueBucket
	wrapped := false
	for slot := start; slot >= 0; slot = scan.next {
		state := scan.state[slot]
		slotRevision := scanSlotRevision(revision, shards, slot)
		next := slot + 1
		if !tracked || state.revision != slotRevision || state.notBefore <= last {
			if s.dueScanFull(chunk, work) {
				idleUntil = 0
				break
			}
			skipEmpty := slot >= 256
			if state.revision != slotRevision {
				state.notBefore = 0
				// The wide seek starts at this shard in a fresh view, so it
				// can run even when writes invalidate the previous due check.
				state.peek = state.peek && skipEmpty
				state.revision = slotRevision
			}
			lower, upper, end := dueShardBounds(hash, last, slot)
			if !state.peek {
				examined := work.examined
				empty := s.collectDueRange(topic, view, &state.cursor, lower, upper, chunk, work, false)
				if examined == work.examined {
					work.examined++ // even a range without keys consumes a work unit
				}
				state.peek = empty && (tracked || skipEmpty)
			}
			if state.peek && !s.dueScanFull(chunk, work) {
				work.examined++
				if skipEmpty {
					state.notBefore, next = s.nextLiveShard(hash, slot, last)
				} else {
					state.notBefore = s.nextShardBucket(lower, end, last)
				}
				state.peek = false
			}
			scan.state[slot] = state
			if skipEmpty && state.peek {
				// Resume the seek here if the due check used the last work unit.
				scan.next, idleUntil = slot, 0
				break
			}
		}
		idleUntil = min(idleUntil, state.notBefore)
		scan.next = scan.shards.next(next)
		if scan.next < 0 {
			scan.next, wrapped = first, true
		}
		if wrapped && scan.next >= start {
			break
		}
	}
	if tracked {
		scan.idleRev, scan.idleUntil = revision, idleUntil
	}
}

// A periodic repair sweep visits every shard in the lane. Each pass
// advances the sweep as far as the dedicated repair budget allows.
func (s *discoveryScanner) collectStandaloneDue(topic string, hash, last uint64, view InterestView, scan *shardedDueScan, revision uint64, shards *storage.TopicRevisionSnapshot, tracked bool, chunk *deliveryChunk, work *dueScanWork) {
	first := scan.shards.next(0)
	if first < 0 {
		return
	}
	if scan.repairAt.IsZero() {
		scan.repairAt = work.started.Add(s.repairScanInterval)
	} else if len(scan.repairPending) == 0 && !work.started.Before(scan.repairAt) {
		for slot, state := range scan.state {
			if len(state.forward.after) != 0 && (!tracked || !state.repairEmpty || scanSlotRevision(revision, shards, slot) != state.repairRevision) {
				scan.repairPending = append(scan.repairPending, slot)
			}
		}
		sort.Slice(scan.repairPending, func(i, j int) bool {
			a, b := scan.repairPending[i], scan.repairPending[j]
			first, second := scan.state[a].repairBucket, scan.state[b].repairBucket
			return first > second || (first == second && a > b)
		})
		if len(scan.repairPending) != 0 {
			scan.repairSweepStarted = work.started
		}
		scan.repairAt = work.started.Add(s.repairScanInterval)
	}
	if s.repairSlot != 0 {
		upper := scan.state[s.repairSlot].forward.after
		if bytes.Compare(s.repairRange.last[:], upper) < 0 {
			upper = append(bytes.Clone(s.repairRange.last[:]), 0)
		}
		if bytes.Compare(s.repairRange.first[:], upper) < 0 {
			scan.repairTarget = scanCursor{after: bytes.Clone(s.repairRange.first[:]), upper: upper}
			scan.repairTargetSlot = s.repairSlot
		}
	}

	if scan.forwardFirst {
		// With a single candidate slot, one pass may serve only one path.
		scan.forwardFirst = false
		s.collectStandaloneForward(topic, hash, last, view, scan, revision, shards, tracked, chunk, work, first)
		s.collectStandaloneRepair(topic, hash, last, view, scan, revision, shards, tracked, chunk, work)
		return
	}
	s.collectStandaloneRepair(topic, hash, last, view, scan, revision, shards, tracked, chunk, work)
	scan.forwardFirst = s.limits.Candidates == 1 && len(chunk.items) == 1
	s.collectStandaloneForward(topic, hash, last, view, scan, revision, shards, tracked, chunk, work, first)
}

func (s *discoveryScanner) collectStandaloneForward(topic string, hash, last uint64, view InterestView, scan *shardedDueScan, revision uint64, shards *storage.TopicRevisionSnapshot, tracked bool, chunk *deliveryChunk, work *dueScanWork, first int) {
	start := scan.shards.next(scan.next)
	if start < 0 {
		start = first
	}
	idleUntil := noDueBucket
	for slot := start; ; {
		state := scan.state[slot]
		slotRevision := scanSlotRevision(revision, shards, slot)
		if !tracked || state.revision != slotRevision || state.notBefore <= last {
			if s.dueScanFull(chunk, work) {
				idleUntil = 0
				break
			}
			lower, upper, end := dueShardBounds(hash, last, slot)
			before := state.forward.after
			examined := work.examined
			work.trackRepair = len(before) == 0
			empty := s.collectDueRange(topic, view, &state.forward, lower, upper, chunk, work, true)
			if work.trackRepair && len(state.forward.after) != 0 {
				state.repairBucket = work.repairBucket
			}
			work.trackRepair = false
			if examined == work.examined {
				work.examined++ // charge the iterator seek even for an empty shard
			}
			if state.repairEmpty && !bytes.Equal(before, state.forward.after) {
				state.repairEmpty = false
			}
			state.notBefore, state.revision = 0, slotRevision
			if empty && tracked && !s.dueScanFull(chunk, work) {
				if len(state.forward.after) != 0 {
					lower = state.forward.after
				}
				state.notBefore = s.nextShardBucket(lower, end, last)
			}
			scan.state[slot] = state
		}
		idleUntil = min(idleUntil, state.notBefore)
		slot = scan.shards.next(slot + 1)
		if slot < 0 {
			slot = first
		}
		scan.next = slot
		if slot == start {
			break
		}
	}
	if tracked {
		scan.idleRev, scan.idleUntil = revision, idleUntil
	}
}

func (s *discoveryScanner) collectStandaloneRepair(topic string, hash, last uint64, view InterestView, scan *shardedDueScan, revision uint64, shards *storage.TopicRevisionSnapshot, tracked bool, chunk *deliveryChunk, forwardWork *dueScanWork) {
	available := s.limits.Candidates - len(chunk.items)
	if available <= 0 || (len(scan.repairPending) == 0 && scan.repairTargetSlot == 0) {
		return
	}
	work := dueScanWork{started: time.Now(), commandSize: forwardWork.commandSize}
	defer func() {
		forwardWork.commandSize = work.commandSize
		forwardWork.started = forwardWork.started.Add(time.Since(work.started))
	}()
	repair := *s
	repair.limits.WorkTime = s.repairScanWorkBudget
	repair.limits.Candidates = len(chunk.items) + min(available, max(1, s.limits.Candidates/2))
	repair.payload = s.repairPayload
	repair.skipKeys = func(key [utils.EventKeySize]byte) bool {
		_, collected := chunk.payloads[string(key[:])]
		return collected || (s.skipKeys != nil && s.skipKeys(key))
	}
	if slot := scan.repairTargetSlot; slot != 0 && !repair.dueScanFull(chunk, &work) {
		lower, dueEnd, _ := dueShardBounds(hash, last, slot)
		before := scan.repairTarget
		repair.collectDueRange(topic, view, &scan.repairTarget, lower, dueEnd, chunk, &work, false)
		if work.failed {
			scan.repairTarget = before
			return
		}
		if scan.repairTarget.upper == nil {
			scan.repairTargetSlot = 0
		}
	}

	for len(scan.repairPending) != 0 && !repair.dueScanFull(chunk, &work) {
		lastPending := len(scan.repairPending) - 1
		slot := scan.repairPending[lastPending]
		state := scan.state[slot]
		slotRevision := scanSlotRevision(revision, shards, slot)
		if len(state.forward.after) != 0 && (!tracked || !state.repairEmpty || slotRevision != state.repairRevision) {
			lower, dueEnd, _ := dueShardBounds(hash, last, slot)
			before := state.cursor
			// An empty seek from the shard start can prove the entire
			// range behind the forward cursor empty at this revision.
			fullRange := len(before.after) == 0 && len(before.upper) == 0 && bytes.Compare(dueEnd, state.forward.after) >= 0
			work.emptyRange = false
			work.trackRepair = fullRange
			if state.cursor.upper == nil {
				state.cursor.upper = state.forward.after
			}
			examined := work.examined
			repair.collectDueRange(topic, view, &state.cursor, lower, dueEnd, chunk, &work, false)
			if work.failed {
				state.cursor = before
			} else if tracked && fullRange && work.emptyRange {
				state.repairEmpty, state.repairRevision = true, slotRevision
			} else if fullRange && !work.emptyRange {
				state.repairBucket = work.repairBucket
			}
			if work.examined == examined {
				work.examined++ // charge the seek, including an empty range
			}
			scan.state[slot] = state
		}
		scan.repairPending = scan.repairPending[:lastPending]
		if work.failed {
			break
		}
	}
	if len(scan.repairPending) == 0 {
		scan.repairSweepStarted = time.Time{}
	}
	s.repairContinues = !work.failed && work.examined != 0 && (len(scan.repairPending) != 0 || scan.repairTargetSlot != 0)
}

// nextLiveShard finds the current slot's earliest future bucket or skips to
// the next slot with keys. New writes invalidate hints through their revision.
func (s *discoveryScanner) nextLiveShard(hash uint64, slot int, last uint64) (notBefore uint64, next int) {
	iter, err := s.discoverySource().NewIter(&storage.IterOptions{LowerBound: shardScanBound(hash, slot), UpperBound: topicScanEnd(hash)})
	if err != nil {
		return 0, slot + 1
	}
	defer iter.Close() //nolint:errcheck
	if iter.First() {
		key := iter.Key()
		if liveSlot := utils.EventShardSlot(key); liveSlot > slot {
			return noDueBucket, liveSlot
		}
		if _, bucket, _, err := utils.ParseEventKey(key); err == nil && bucket > last {
			return bucket, slot + 1
		}
		return 0, slot + 1
	}
	if iter.Error() != nil {
		return 0, slot + 1
	}
	return noDueBucket, 2 * utils.MaxVirtualShards
}

// Empty-shard hints are scoped to the topic revision captured before the
// scan's snapshot. A successful insert invalidates a hint even if the insert
// is behind the cursor or earlier than the shard's old first key.
func (s *discoveryScanner) nextShardBucket(lower, upper []byte, last uint64) uint64 {
	iter, err := s.discoverySource().NewIter(&storage.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return 0
	}
	defer iter.Close() //nolint:errcheck
	if iter.First() {
		_, bucket, _, err := utils.ParseEventKey(iter.Key())
		if err != nil {
			// Without a valid first event we have no useful idle bound.
			return 0
		}
		if bucket <= last {
			return 0
		}
		return bucket
	}
	if iter.Error() == nil {
		return noDueBucket
	}
	return 0
}

func watchTopic(db storage.DB, hash uint64) *storage.TopicRevision {
	if db, ok := db.(storage.TopicRevisioner); ok {
		return db.WatchTopic(hash)
	}
	return nil
}

func cacheRevision(db storage.DB, watch *storage.TopicRevision, shards *storage.TopicRevisionSnapshot) (uint64, bool) {
	if watch != nil {
		return watch.Read(shards), true
	}
	if db, ok := db.(storage.CacheRevisioner); ok {
		return db.CacheRevision(), true
	}
	return 0, false
}
