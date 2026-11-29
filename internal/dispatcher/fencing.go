package dispatcher

import (
	"context"
	"time"

	"github.com/futureq-io/futureq/pkg/raft/metadata"
	"github.com/futureq-io/stormoar/v4"
)

// ConsumerReadPermit is the default delivery permit and legacy fencing floor.
// Production fencing uses the maximum permit registered in metadata Raft.
const ConsumerReadPermit = time.Second

// NewConsumerReadBarrier checks both Raft shards before a replica scans. Every
// channel send and gRPC sender checks the resulting permit's epoch and expiry.
func NewConsumerReadBarrier(ctx context.Context, nh *dragonboat.NodeHost, sm *metadata.MetadataStateMachine, hub *Hub, shardID uint64) func() error {
	return newConsumerReadBarrier(ctx, func(ctx context.Context, shard uint64) error {
		_, err := nh.SyncRead(ctx, shard, nil)
		return err
	}, sm.ConsumerVersion, hub, shardID)
}

func newConsumerReadBarrier(ctx context.Context, read func(context.Context, uint64) error, version func() (uint64, bool), hub *Hub, shardID uint64) func() error {
	return func() error {
		started := time.Now()
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		// These shards have independent read indexes. Both must succeed, but
		// neither read needs the other's result. Join both, including on error.
		results := make(chan error, 2)
		for _, shard := range []uint64{metadata.MetadataShardID, shardID} {
			go func() { results <- read(callCtx, shard) }()
		}
		var readErr error
		for range 2 {
			if err := <-results; err != nil && readErr == nil {
				readErr = err
				cancel()
			}
		}
		if readErr != nil {
			return readErr
		}
		epoch, _ := version()
		hub.GrantDeliveryPermit(epoch, started)
		return nil
	}
}
