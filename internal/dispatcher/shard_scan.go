package dispatcher

import (
	"bytes"
	"time"

	"github.com/futureq-io/futureq/internal/storage"
	"github.com/futureq-io/futureq/pkg/utils"
)

type shardScanRange struct {
	slots           shardSlotRanges
	includeLegacy   bool
	epoch           uint64
	assignmentEpoch uint64
}

type shardScanState struct {
	rangeKeys    shardScanRange
	cursor       scanCursor
	generation   uint64
	futureAfter  []byte
	futureScanAt time.Time
	futureIdle   time.Duration
	scanning     bool
	dueScanAt    time.Time
}

// Split each layout independently so a mixed backlog cannot put all of the
// active layout's shards in one lane. In cluster mode lane zero also covers
// unsharded keys.
func splitShardScans(view InterestView, workers int, layouts int) []shardScanState {
	// Each layout has at most this many slots to split into nonempty ranges.
	workers = min(workers, utils.MaxVirtualShards)
	lanes := make([]shardScanState, workers)
	lanes[0].rangeKeys.includeLegacy = !view.standaloneShardScans
	lanes[0].rangeKeys.epoch = view.Epoch
	lanes[0].rangeKeys.assignmentEpoch = view.assignmentEpoch
	used := 1
	for count := 1; count <= utils.MaxVirtualShards; count *= 2 {
		if layouts&count == 0 {
			continue
		}
		slots := view.ownedShardSlots(count)
		n := 0
		for _, r := range slots {
			n += r.end - r.first
		}
		parallel := min(n, workers)
		used = max(used, parallel)
		rangeIdx, assigned := 0, 0
		for lane := range parallel {
			r := &lanes[lane].rangeKeys
			r.epoch = view.Epoch
			r.assignmentEpoch = view.assignmentEpoch
			for end := int(int64(lane+1) * int64(n) / int64(parallel)); assigned < end; {
				first := slots[rangeIdx].first
				size := min(end-assigned, slots[rangeIdx].end-first)
				r.slots = append(r.slots, shardSlotRange{first, first + size})
				assigned += size
				slots[rangeIdx].first += size
				if slots[rangeIdx].first == slots[rangeIdx].end {
					rangeIdx++
				}
			}
		}
	}
	return lanes[:used]
}

func (r *shardScanRange) matches(view InterestView) bool {
	return r == nil || (r.epoch == view.Epoch && r.assignmentEpoch == view.assignmentEpoch)
}

// One positioned key establishes that a layout is present. Skip directly to
// the next layout boundary, so the probe costs no more seeks than layouts.
func discoverShardLayouts(source storage.IteratorSource, hash uint64) (int, error) {
	iter, err := source.NewIter(&storage.IterOptions{LowerBound: shardScanBound(hash, 1), UpperBound: topicScanEnd(hash)})
	if err != nil {
		return 0, err
	}
	defer iter.Close() //nolint:errcheck
	layouts := 0
	for valid := iter.First(); valid; {
		slot := utils.EventShardSlot(iter.Key())
		if slot == 0 {
			valid = iter.Next()
			continue
		}
		count := utils.SlotShardCount(slot)
		layouts |= count
		if count == utils.MaxVirtualShards {
			break
		}
		valid = iter.SeekGE(shardScanBound(hash, 2*count))
	}
	return layouts, iter.Error()
}

func (r *shardScanRange) bounds(hash uint64, lower, upper []byte) ([]byte, []byte) {
	if !r.includeLegacy {
		if len(r.slots) == 0 {
			return upper, upper
		}
		first := shardScanBound(hash, r.slots[0].first)
		if bytes.Compare(lower, first) < 0 {
			lower = first
		}
	}
	last := 1 // include the unsharded range even when no layouts are present
	if len(r.slots) != 0 {
		last = r.slots[len(r.slots)-1].end
	}
	if last < 2*utils.MaxVirtualShards {
		end := shardScanBound(hash, last)
		if bytes.Compare(end, upper) < 0 {
			upper = end
		}
	}
	return lower, upper
}

func shardScanBound(hash uint64, slot int) []byte {
	return utils.ShardStorageBucket(slot, 0).Prefix(hash)
}

func topicScanEnd(hash uint64) []byte {
	return append(utils.ShardStorageBucket(2*utils.MaxVirtualShards-1, utils.MaxVirtualTimeBucket).EventKey(hash, ^uint64(0)), 0)
}

func splitScanBudget(total, index, workers int) int {
	share := total / workers
	if index < total%workers {
		share++
	}
	return share
}

const noDueBucket = ^uint64(0)

type repairRange struct {
	first, last [utils.EventKeySize]byte
	queued      time.Time
}

type shardDueState struct {
	cursor         scanCursor
	forward        scanCursor // standalone only, retains its position at the end of a scan
	revision       uint64
	notBefore      uint64
	peek           bool // the bounded due range was empty; check for live keys
	repairEmpty    bool
	repairRevision uint64
	repairBucket   uint64
}

// A discovery lane owns this state until its result is returned to the
// scheduler. Each shard has a frozen endpoint and its own cyclic cursor.
type shardedDueScan struct {
	shards             shardSlotRanges // zero denotes the unsharded time-ordered range
	state              map[int]shardDueState
	next               int
	layouts            int
	layoutRev          uint64
	idleUntil          uint64
	idleRev            uint64
	repairAt           time.Time // earliest start of the next standalone sweep
	repairSweepStarted time.Time
	repairPending      []int // ordered at the start of a sweep
	repairTarget       scanCursor
	repairTargetSlot   int
	forwardFirst       bool                           // rotate when there is only one available candidate slot
	watch              *storage.TopicRevision         // synchronous scan only
	revisions          *storage.TopicRevisionSnapshot // synchronous scan only
}

// A lane whose earliest hint is still in the future can stay idle even when
// writes to other lanes have advanced the topic revision.
func (scan *shardedDueScan) idle(last, revision uint64, shards *storage.TopicRevisionSnapshot) bool {
	if scan == nil || scan.idleUntil <= last {
		return false
	}
	if len(scan.repairPending) != 0 || scan.repairTargetSlot != 0 || (!scan.repairAt.IsZero() && !time.Now().Before(scan.repairAt)) {
		return false
	}
	if scan.idleRev == revision {
		return true
	}
	if shards == nil {
		return false
	}
	for slot, version := range shards.Shards {
		if version > scan.idleRev && scan.shards.next(slot) == slot {
			return false
		}
	}
	return true
}

func scanSlotRevision(revision uint64, shards *storage.TopicRevisionSnapshot, slot int) uint64 {
	if shards != nil {
		return shards.Shards[slot]
	}
	return revision
}

func dueShardOrder(shards *shardScanRange) shardSlotRanges {
	if !shards.includeLegacy {
		return shards.slots
	}
	return append(shardSlotRanges{{0, 1}}, shards.slots...)
}

func dueShardBounds(hash, last uint64, slot int) (lower, dueEnd, end []byte) {
	if slot == 0 {
		return utils.TopicLowerBound(hash), utils.DueUpperBound(hash, last), shardScanBound(hash, 1)
	}
	lower = shardScanBound(hash, slot)
	if slot < 2*utils.MaxVirtualShards-1 {
		end = shardScanBound(hash, slot+1)
	} else {
		end = topicScanEnd(hash)
	}
	dueEnd = end
	if last < utils.MaxVirtualTimeBucket {
		dueEnd = utils.ShardStorageBucket(slot, last+1).Prefix(hash)
	}
	return lower, dueEnd, end
}
