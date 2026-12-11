/*
Copyright © 2025 FutureQ Authors
*/
package main

import (
	"context"
	stdLogger "log"
	"runtime"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	grpcserver "github.com/futureq-io/futureq/internal/api/grpc"
	"github.com/futureq-io/futureq/internal/app"
	"github.com/futureq-io/futureq/internal/config"
	"github.com/futureq-io/futureq/internal/dispatcher"
	"github.com/futureq-io/futureq/internal/metrics"
	"github.com/futureq-io/futureq/pkg/log"
	pb "github.com/futureq-io/protocol/proto/go"
	"github.com/futureq-io/stormoar/v4/statemachine"
)

var joinSeeds []string

// startCmd represents the server command
var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the FutureQ broker",
	Long: `Start the FutureQ broker.

To join an existing cluster, pass one or more seed addresses:
  futureq start -c node2.yaml --join 10.0.0.1:8443 --join 10.0.0.2:8443

On first start, the node contacts each seed in order until one accepts
its JoinCluster request. Membership is registered on both the event
shard and the metadata group. Subsequent restarts skip the join flow
automatically (local Raft data is detected).`,
	Run: startRun,
}

func init() {
	startCmd.Flags().StringSliceVar(&joinSeeds, "join", nil, "gRPC addresses of seed nodes to join (repeatable)")
}

func startRun(cmd *cobra.Command, _ []string) {
	cfg, err := config.Load(cfgFile)
	if err != nil {
		stdLogger.Fatalf("failed to load config: %v", err)
	}

	logger, err := log.InitLogger(cfg.Observability.Logging)
	if err != nil {
		stdLogger.Fatalf("failed to init logger: %v", err)
	}

	// ── Initialise app: storage + repository ───────────────────────────────────
	a, err := app.Init(cfg, logger)
	if err != nil {
		logger.Fatal("failed to init app", zap.Error(err))
	}

	if err := a.WithRepositories(); err != nil {
		logger.Fatal("failed to init repositories", zap.Error(err))
	}

	// ── Join an existing cluster if requested ────────────────────────────────
	// Only performed on a fresh node (no local Raft data). Restarts detect
	// the existing data and skip the join flow entirely.
	seeds := cfg.Cluster.JoinSeeds
	if cmd.Flags().Changed("join") {
		seeds = joinSeeds
	}
	joining := false
	if cfg.Cluster.Enabled {
		if err := a.OpenRaft(); err != nil {
			logger.Fatal("failed to open raft storage", zap.Error(err))
		}
		switch {
		case a.HasRaftData():
			logger.Info("local raft data found, skipping join flow")
			joining = len(seeds) > 0
		case len(seeds) > 0:
			joinCluster(cfg, seeds, logger)
			joining = true
		case len(cfg.Cluster.Raft.InitialMembers) == 0:
			logger.Fatal("fresh cluster node requires cluster.raft.initialMembers or cluster.joinSeeds")
		}
	}

	// ── Dispatcher components ─────────────────────────────────────────────────
	wakeCh := make(chan struct{}, 1)
	strategy := dispatcher.NewRoundRobinStrategy()
	hub := dispatcher.NewHub(strategy, logger, wakeCh)

	inFlightTimeout := cfg.Delivery.InFlightTimeout
	deleteInterval := cfg.Delivery.DeleteBatchInterval
	dispatchInterval := cfg.Delivery.DispatchPollInterval
	janitorInterval := cfg.Delivery.TTLSweepInterval

	// ── Build the delete backend ────────────────────────────────────────────────
	// In Raft mode: route deletions through SyncPropose(DeleteBatchCmd).
	// In standalone mode: write deletions directly to the local storage engine.
	var deleteBackend dispatcher.DeleteBackend
	if cfg.Cluster.Enabled {
		proposeDelete := func(cmd []byte) error {
			ctx, cancel := context.WithTimeout(a.Ctx, cfg.Publish.ProposalTimeout)
			defer cancel()
			session := a.NodeHost.GetNoOPSession(cfg.Cluster.ShardID)
			_, err := a.NodeHost.SyncPropose(ctx, session, cmd)
			return err
		}
		deleteBackend = dispatcher.NewRaftDeleteBackend(proposeDelete, logger)
	} else {
		deleteBackend = dispatcher.NewDirectDeleteBackend(a.DB, logger)
	}

	var proposeDelivery func([]byte) (statemachine.Result, error)
	recipients := hub.LocalDeliveryRecipients
	if cfg.Cluster.Enabled {
		recipients = func(topic string) (uint64, []string, bool) {
			return a.MetadataSM.DeliveryRecipients(topic)
		}
		proposeDelivery = func(cmd []byte) (statemachine.Result, error) {
			parent := a.Ctx
			select {
			case <-a.Ctx.Done():
				// An authorization interrupted by shutdown can still refund
				// its reservation while Raft is available.
				parent = a.ShutCtx
			default:
			}
			ctx, cancel := context.WithTimeout(parent, cfg.Publish.ProposalTimeout)
			defer cancel()
			return a.NodeHost.SyncPropose(ctx, a.NodeHost.GetNoOPSession(cfg.Cluster.ShardID), cmd)
		}
	}

	ledger := dispatcher.NewDeliveryLedger(a.DB, recipients, deleteBackend, proposeDelivery)
	if cfg.Cluster.Enabled {
		ledger.SetRetryOwner(cfg.Cluster.NodeID)
		ledger.ProposeContext = func(ctx context.Context, cmd []byte) (statemachine.Result, error) {
			ctx, cancel := context.WithTimeout(ctx, cfg.Publish.ProposalTimeout)
			defer cancel()
			return a.NodeHost.SyncPropose(ctx, a.NodeHost.GetNoOPSession(cfg.Cluster.ShardID), cmd)
		}
	}
	deleter := dispatcher.NewDeleter(ledger, deleteInterval, logger)
	deleter.AckQueueCapacity = cfg.Delivery.AckQueueCapacity
	ledger.ConfigureRetryOutcomes(cfg.Delivery.AckQueueCapacity)
	if cfg.Cluster.Enabled {
		// Overlap consensus waits without releasing tracking before commit
		// or accumulating unbounded proposal goroutines during quorum loss.
		deleter.MaxConcurrentFlushes = cfg.Delivery.DeleteWorkers
	}
	deleter.AcknowledgeBatch = ledger.Acknowledge
	deleter.OnAcknowledged = hub.RemoveAcknowledgedBatch
	disp := dispatcher.NewDispatcher(
		a.DB, hub, deleter,
		dispatchInterval, inFlightTimeout,
		wakeCh, logger,
	)
	disp.PublishedReceipts = true
	disp.HeapType = cfg.Delivery.HeapType
	logger.Info("delivery heap selected", zap.String("heapType", string(disp.HeapType)))
	disp.TimeBucket = cfg.Delivery.TimeBucket
	disp.RepairScanInterval = cfg.Delivery.RepairScanInterval
	disp.RepairScanWorkBudget = cfg.Delivery.RepairScanWorkBudget
	disp.DiscoveryWorkers = cfg.Delivery.DiscoveryWorkers
	disp.ShardWorkers = cfg.Delivery.ShardWorkers
	if cpus := runtime.GOMAXPROCS(0); disp.ShardWorkers > cpus/disp.DiscoveryWorkers {
		logger.Warn("configured discovery and shard worker product exceeds GOMAXPROCS",
			zap.Int("discoveryWorkers", disp.DiscoveryWorkers), zap.Int("shardWorkers", disp.ShardWorkers), zap.Int("gomaxprocs", cpus))
	}
	disp.PreloadScanIdleMaxInterval = cfg.Delivery.PreloadScanIdleMaxInterval
	disp.PreloadLookahead = cfg.Delivery.PreloadLookahead
	disp.PreloadMaxMessages = cfg.Delivery.PreloadMaxMessages
	prepareBytes, _ := cfg.Delivery.PrepareBatchBytes.Bytes() // validated during Load
	disp.Limits = dispatcher.ScanLimits{
		Candidates: cfg.Delivery.PrepareBatchSize, Examined: cfg.Delivery.ScanMaxKeys,
		Bytes: int(prepareBytes), WorkTime: cfg.Delivery.ScanWorkBudget,
		ValidationTimeout: cfg.Delivery.ValidationTimeout, Workers: cfg.Delivery.DeliveryWorkers,
	}
	a.Subscriptions.ApplyLocal = ledger.ApplySubscription
	ledger.OnDelete = func(keys [][]byte) {
		disp.RemoveInFlightBatch(keys)
		hub.RemoveDeletedBatch(keys)
	}

	// Wire the OnDelete callback so the deleter notifies the dispatcher when
	// a delete completes — removes the key from the in-flight tracker.
	deleter.OnDelete = func(key []byte) {
		disp.RemoveInFlight(key)
		hub.RemoveDeletedBatch([][]byte{key})
	}
	// ── Prometheus metrics server ──────────────────────────────────────────────
	// Start before Raft so the liveness/readiness probes have something to hit
	// while the Raft cluster is still forming.
	metricsSrv := metrics.NewServer(cfg.Observability.Metrics.Listen, logger)
	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		metricsSrv.Run(a.Ctx)
	}()

	// ── Start Raft (must be after WithRepositories so the repo is ready) ──────
	// onDeleteKeys is called by the state machine after each DeleteBatchCmd
	// is committed. We wire it to the dispatcher so in-flight entries are
	// removed immediately without waiting for the next scan pass.
	if cfg.Cluster.Enabled {
		hub.OnNack = disp.RemoveInFlight
		if err := a.StartRaft(joining, func(keys [][]byte) {
			ledger.RemoveRetryTransports(keys)
			ledger.OnDelete(keys)
		}, ledger.CompleteRetryAttempts, ledger.ReconcileRetryAttempts, hub.SetEventSnapshotRecovery); err != nil {
			logger.Fatal("failed to start raft", zap.Error(err))
		}
		hub.SetGroupMembership(a.MetadataSM.ConsumerGroup)
		hub.SetDeliveryView(a.MetadataSM.TopicDeliverySnapshot)
		hub.SetLocalReplica(cfg.Cluster.NodeID)
		hub.SetShardDistribution(a.MetadataSM.ShardDistribution)
		hub.SetDeliveryFence(a.MetadataSM.ConsumerVersion, inFlightTimeout)
		hub.SetReadPermit(cfg.Delivery.ReadPermit)
		a.MetadataSM.SetConsumerBarrier(hub.WithConsumerBarrier)
		disp.ReadBarrier = dispatcher.NewConsumerReadBarrier(a.Ctx, a.NodeHost, a.MetadataSM, hub, cfg.Cluster.ShardID)
		// Clear subscriptions from an earlier process before this node serves
		// new streams. A crash cannot run the stream's unregister defer.
		ctx, cancel := context.WithTimeout(a.Ctx, 10*time.Second)
		if err := a.MetadataSvc.ReconcileNodeConsumers(ctx, cfg.Cluster.ShardID, cfg.Cluster.NodeID, nil); err != nil {
			logger.Warn("initial consumer reconciliation failed", zap.Error(err))
		}
		cancel()
		a.RegisterComponentWithShutdown()
		go func() {
			defer a.ComponentShutdownDone()
			consumerMetadataLoop(a.Ctx, a, hub, logger)
		}()
	} else {
		hub.EnableStandaloneShardScans()
		hub.OnNack = func(key []byte) {
			disp.RemoveInFlight(key)
			hub.NotifyRepair(key)
		}
		ledger.OnRetryExpired = hub.NotifyRepair
	}

	a.RegisterComponentWithShutdown()
	go func() { defer a.ComponentShutdownDone(); a.Subscriptions.Run(a.Ctx) }()

	// ── TTL Janitor ───────────────────────────────────────────────────────────
	janitor := dispatcher.NewTTLJanitor(a.DB, deleter, janitorInterval, logger)

	// ── Start background goroutines ───────────────────────────────────────────
	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		deleter.Run(a.Ctx)
	}()

	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		disp.Run(a.Ctx)
	}()

	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		janitor.Run(a.Ctx)
	}()

	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		ledger.RunRetryExpiry(a.Ctx, dispatchInterval, a.Subscriptions.IsLeader, logger)
	}()

	a.RegisterComponentWithShutdown()
	go func() {
		defer a.ComponentShutdownDone()
		runRetryWorkers(a, ledger, max(2, deleter.MaxConcurrentFlushes), logger)
	}()

	// ── gRPC server ───────────────────────────────────────────────────────────
	grpcserver.New(cfg.API.GRPC, hub, deleter, logger, ledger).
		Listen().
		WaitForShutdown(a.Ctx)

	// ── Block until SIGTERM / SIGINT ──────────────────────────────────────────
	if err := a.WithGracefulShutdown(); err != nil {
		logger.Fatal("failed to graceful shutdown", zap.Error(err))
	}
}

// Keep the owner and Raft proposal context alive until outcomes and refunds drain.
func runRetryWorkers(a *app.App, ledger *dispatcher.DeliveryLedger, workers int, logger *zap.Logger) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(a.Ctx))
	ownerDone := make(chan struct{})
	go func() {
		defer close(ownerDone)
		if a.Config().Cluster.Enabled {
			cfg := a.Config().Delivery
			ledger.RunRetryOwner(ctx, cfg.RetryOwnerLease, cfg.RetryOwnerMaxClockSkew, logger)
		}
	}()
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		var group sync.WaitGroup
		group.Go(func() { ledger.RunRetryOutcomes(ctx, workers, logger) })
		group.Go(func() { ledger.RunRetryRefunds(ctx, a.Config().Delivery.DispatchPollInterval, logger) })
		group.Wait()
	}()

	<-a.Ctx.Done()
	ledger.StopRetryOutcomeAdmission()
	select {
	case <-drainDone:
	case <-a.ShutCtx.Done():
		logger.Warn("delivery retry drain timed out with outcomes or refunds still pending")
	}
	cancel()
	<-drainDone
	<-ownerDone
}

// consumerMetadataLoop drains deliveries, reconciles subscriptions, and fences
// unavailable replicas after their bounded delivery authorization expires.
func consumerMetadataLoop(ctx context.Context, a *app.App, hub *dispatcher.Hub, logger *zap.Logger) {
	coordinator := dispatcher.NewConsumerCoordinator(hub, a.MetadataSM, a.MetadataSvc,
		a.Config().Cluster.ShardID, a.Config().Cluster.NodeID, a.Config().Delivery.InFlightTimeout, logger)
	coordinator.ShardDistribution = a.Config().Delivery.ShardDistribution
	coordinator.Run(ctx)
}

// joinCluster contacts each seed in order until one accepts this node's
// JoinCluster request. Membership is registered on both the event shard
// and the metadata group by the seed.
func joinCluster(cfg *config.Config, seeds []string, logger *zap.Logger) {
	req := &pb.JoinRequest{
		NodeId:      cfg.Cluster.NodeID,
		RaftAddress: cfg.Cluster.Raft.Advertise,
		GrpcAddress: cfg.API.GRPC.Advertise,
	}

	for _, seed := range seeds {
		logger.Info("attempting to join cluster via seed",
			zap.String("seed", seed),
			zap.Uint64("node_id", cfg.Cluster.NodeID),
		)

		conn, err := grpc.NewClient(seed, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			logger.Warn("failed to connect to seed", zap.String("seed", seed), zap.Error(err))
			continue
		}

		client := pb.NewFutureQClusterClient(conn)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		resp, err := client.JoinCluster(ctx, req)
		cancel()
		_ = conn.Close()

		if err != nil {
			logger.Warn("JoinCluster RPC failed",
				zap.String("seed", seed),
				zap.Error(err),
			)
			continue
		}
		if !resp.Success {
			logger.Warn("seed rejected join",
				zap.String("seed", seed),
				zap.String("error", resp.ErrorMessage),
			)
			continue
		}

		logger.Info("successfully joined cluster",
			zap.String("seed", seed),
			zap.Uint64("node_id", cfg.Cluster.NodeID),
		)
		return
	}

	logger.Fatal("failed to join cluster: all seeds exhausted",
		zap.Strings("seeds", seeds),
	)
}
