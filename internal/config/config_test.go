package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"gopkg.in/yaml.v2"
)

type ConfigSuite struct {
	suite.Suite
}

func TestConfigSuite(t *testing.T) {
	suite.Run(t, new(ConfigSuite))
}

func (s *ConfigSuite) TestRetryOwnerLeaseConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal(15*time.Second, cfg.Delivery.RetryOwnerLease)

	path := s.writeConfig("delivery:\n  retryOwnerLease: 24s\n")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(24*time.Second, cfg.Delivery.RetryOwnerLease)

	s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERLEASE", "30s")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(30*time.Second, cfg.Delivery.RetryOwnerLease)

	for _, value := range []string{"0s", "-1s", "1500us"} {
		s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERLEASE", value)
		_, err = Load(path)
		s.Require().ErrorContains(err, "delivery.retryOwnerLease must be a positive whole number of milliseconds")
	}
}

func (s *ConfigSuite) TestRetryOwnerLeaseLeavesTimeForClusterRenewal() {
	path := s.writeConfig("cluster:\n  enabled: true\n  nodeId: 1\n  raft:\n    advertise: 'node1.example:50005'\n    initialMembers: {1: 'node1.example:50005'}\napi:\n  grpc:\n    advertise: 'node1.example:8443'\npublish:\n  proposalTimeout: 8s\n")
	s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERLEASE", "23999ms")
	_, err := Load(path)
	s.Require().ErrorContains(err, "at least three times publish.proposalTimeout")

	s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERLEASE", "24s")
	cfg, err := Load(path)
	s.Require().NoError(err)
	s.Equal(24*time.Second, cfg.Delivery.RetryOwnerLease)
}

func (s *ConfigSuite) TestRetryOwnerMaxClockSkewConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal(2*time.Second, cfg.Delivery.RetryOwnerMaxClockSkew)

	path := s.writeConfig("delivery:\n  retryOwnerMaxClockSkew: 1500ms\n")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(1500*time.Millisecond, cfg.Delivery.RetryOwnerMaxClockSkew)

	s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERMAXCLOCKSKEW", "0s")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Zero(cfg.Delivery.RetryOwnerMaxClockSkew)

	for _, value := range []string{"-1ms", "1500us"} {
		s.T().Setenv("FUTUREQ_DELIVERY_RETRYOWNERMAXCLOCKSKEW", value)
		_, err = Load(path)
		s.Require().ErrorContains(err, "delivery.retryOwnerMaxClockSkew must be a nonnegative whole number of milliseconds")
	}
}

func (s *ConfigSuite) TestVirtualShardCountMinimum() {
	cfg, err := Load(s.writeConfig("storage:\n  virtualShards: 1\n"))
	s.Require().NoError(err)
	s.Equal(1, cfg.Storage.VirtualShards)

	_, err = Load(s.writeConfig("storage:\n  virtualShards: 0\n"))
	s.Require().ErrorContains(err, "storage.virtualShards must be a power of two from 1")
}

func (s *ConfigSuite) TestExampleConfigMatchesDefault() {
	require := s.Require()

	examplePath := filepath.Join("../..", "config.example.yaml")
	exampleBytes, err := os.ReadFile(examplePath)
	require.NoError(err)

	var exampleMap map[string]interface{}
	err = yaml.Unmarshal(exampleBytes, &exampleMap)
	require.NoError(err)

	defaultBytes, err := yaml.Marshal(defaultConfig)
	require.NoError(err)

	var defaultMap map[string]interface{}
	err = yaml.Unmarshal(defaultBytes, &defaultMap)
	require.NoError(err)

	require.Equal(defaultMap, exampleMap)

	fromDefaults, err := Load("")
	require.NoError(err)
	fromExample, err := Load(examplePath)
	require.NoError(err)
	require.Equal(fromDefaults, fromExample)
}

func (s *ConfigSuite) TestPartialFileAndEnvironmentOverrides() {
	path := s.writeConfig("api:\n  grpc:\n    listen: '127.0.0.1:8444'\ndelivery:\n  inFlightTimeout: 9s\n")
	s.T().Setenv("FUTUREQ_API_GRPC_LISTEN", "127.0.0.1:8445")
	s.T().Setenv("FUTUREQ_CLUSTER_NODEID", "7")
	s.T().Setenv("FUTUREQ_DELIVERY_INFLIGHTTIMEOUT", "11s")
	s.T().Setenv("FUTUREQ_STORAGE_PEBBLE_CACHESIZE", "32MiB")
	s.T().Setenv("FUTUREQ_STORAGE_PEBBLE_COMPACTIONCONCURRENCY", "3")

	cfg, err := Load(path)
	s.Require().NoError(err)
	s.Equal("127.0.0.1:8445", cfg.API.GRPC.Listen)
	s.Equal(uint64(7), cfg.Cluster.NodeID)
	s.Equal(11*time.Second, cfg.Delivery.InFlightTimeout)
	s.Equal(Size("32MiB"), cfg.Storage.Pebble.CacheSize)
	s.Equal(3, cfg.Storage.Pebble.CompactionConcurrency)
	s.Equal(time.Millisecond, cfg.Delivery.TimeBucket)
}

func (s *ConfigSuite) TestClusterBootstrapAndJoinSettings() {
	bootstrap := s.writeConfig("cluster:\n  enabled: true\n  nodeId: 1\n  raft:\n    advertise: 'node1.example:50005'\n    initialMembers:\n      1: 'node1.example:50005'\napi:\n  grpc:\n    advertise: 'node1.example:8443'\n")
	cfg, err := Load(bootstrap)
	s.Require().NoError(err)
	s.Equal("node1.example:50005", cfg.Cluster.Raft.InitialMembers[1])

	s.T().Setenv("FUTUREQ_CLUSTER_RAFT_INITIALMEMBERS", "{1: 'node1.example:50005'}")
	cfg, err = Load(bootstrap)
	s.Require().NoError(err)
	s.Equal("node1.example:50005", cfg.Cluster.Raft.InitialMembers[1])

	s.T().Setenv("FUTUREQ_CLUSTER_RAFT_INITIALMEMBERS", "{}")
	s.T().Setenv("FUTUREQ_CLUSTER_JOINSEEDS", "node2.example:8443,node3.example:8443")
	cfg, err = Load(bootstrap)
	s.Require().NoError(err)
	s.Empty(cfg.Cluster.Raft.InitialMembers)
	s.Equal([]string{"node2.example:8443", "node3.example:8443"}, cfg.Cluster.JoinSeeds)
}

func (s *ConfigSuite) TestEmptyEnvironmentValueDisablesMetrics() {
	s.T().Setenv("FUTUREQ_OBSERVABILITY_METRICS_LISTEN", "")
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Empty(cfg.Observability.Metrics.Listen)
}

func (s *ConfigSuite) TestAutoAckPolicyOverrides() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.False(cfg.Delivery.Subscriptions.AllowAutoAck)
	path := s.writeConfig("delivery:\n  subscriptions:\n    allowAutoAck: true\n")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.True(cfg.Delivery.Subscriptions.AllowAutoAck)
	s.T().Setenv("FUTUREQ_DELIVERY_SUBSCRIPTIONS_ALLOWAUTOACK", "false")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.False(cfg.Delivery.Subscriptions.AllowAutoAck)
}

func (s *ConfigSuite) TestShardDistributionConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal("consumerCount", string(cfg.Delivery.ShardDistribution))
	cfg, err = Load(s.writeConfig("delivery:\n  shardDistribution: replicaCount\n"))
	s.Require().NoError(err)
	s.Equal("replicaCount", string(cfg.Delivery.ShardDistribution))
	s.T().Setenv("FUTUREQ_DELIVERY_SHARDDISTRIBUTION", "invalid")
	_, err = Load("")
	s.Require().ErrorContains(err, "delivery.shardDistribution")
}

func (s *ConfigSuite) TestShardWorkerConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal(1, cfg.Delivery.ShardWorkers)
	cfg, err = Load(s.writeConfig("delivery:\n  discoveryWorkers: 3\n  shardWorkers: 32\n"))
	s.Require().NoError(err)
	s.Equal(32, cfg.Delivery.ShardWorkers)
	s.T().Setenv("FUTUREQ_DELIVERY_SHARDWORKERS", "0")
	_, err = Load("")
	s.Require().ErrorContains(err, "delivery.shardWorkers")
}

func (s *ConfigSuite) TestRepairScanIntervalConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal(5*time.Millisecond, cfg.Delivery.RepairScanInterval)

	path := s.writeConfig("delivery:\n  repairScanInterval: 20ms\n")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(20*time.Millisecond, cfg.Delivery.RepairScanInterval)

	s.T().Setenv("FUTUREQ_DELIVERY_REPAIRSCANINTERVAL", "40ms")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(40*time.Millisecond, cfg.Delivery.RepairScanInterval)

	for _, value := range []string{"0s", "-1ms"} {
		s.T().Setenv("FUTUREQ_DELIVERY_REPAIRSCANINTERVAL", value)
		_, err = Load(path)
		s.Require().ErrorContains(err, "delivery.repairScanInterval must be positive")
	}
}

func (s *ConfigSuite) TestRepairScanWorkBudgetConfiguration() {
	cfg, err := Load("")
	s.Require().NoError(err)
	s.Equal(time.Millisecond, cfg.Delivery.RepairScanWorkBudget)

	path := s.writeConfig("delivery:\n  repairScanWorkBudget: 2ms\n")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(2*time.Millisecond, cfg.Delivery.RepairScanWorkBudget)

	s.T().Setenv("FUTUREQ_DELIVERY_REPAIRSCANWORKBUDGET", "3ms")
	cfg, err = Load(path)
	s.Require().NoError(err)
	s.Equal(3*time.Millisecond, cfg.Delivery.RepairScanWorkBudget)

	for _, value := range []string{"0s", "51ms"} {
		s.T().Setenv("FUTUREQ_DELIVERY_REPAIRSCANWORKBUDGET", value)
		_, err = Load(path)
		s.Require().ErrorContains(err, "delivery.repairScanWorkBudget must be in (0,50ms]")
	}
}

func (s *ConfigSuite) TestInvalidEnvironmentValueFails() {
	s.T().Setenv("FUTUREQ_CLUSTER_NODEID", "not-a-number")
	_, err := Load("")
	s.Require().ErrorContains(err, "nodeId")
}

func (s *ConfigSuite) TestRejectsUnknownAndInvalidValues() {
	tests := []struct{ name, yaml, want string }{
		{"old schema", "server:\n  listen: ':8443'\n", "server"},
		{"unknown nested key", "api:\n  grpc:\n    maxConns: 10\n", "maxconns"},
		{"version", "configVersion: 2\n", "configVersion"},
		{"size", "api:\n  grpc:\n    maxSendMessageSize: 0KiB\n", "maxSendMessageSize"},
		{"send limit below DLQ minimum", "api:\n  grpc:\n    maxSendMessageSize: 89B\n", "maxSendMessageSize must be at least 90B"},
		{"missing advertise", "cluster:\n  enabled: true\n", "api.grpc.advertise"},
		{"unspecified advertise", "cluster:\n  enabled: true\napi:\n  grpc:\n    advertise: '0.0.0.0:8443'\n", "api.grpc.advertise"},
		{"bootstrap and join", "cluster:\n  enabled: true\n  joinSeeds: ['node2.example:8443']\n  raft:\n    advertise: 'node1.example:50005'\n    initialMembers: {1: 'node1.example:50005'}\napi:\n  grpc:\n    advertise: 'node1.example:8443'\n", "cannot both be set"},
		{"missing bolt file", "storage:\n  engine: bolt\n  bolt:\n    file: ''\n", "storage.bolt.file"},
		{"zero dispatch interval", "delivery:\n  dispatchPollInterval: 0s\n", "delivery intervals"},
		{"zero compaction concurrency", "storage:\n  pebble:\n    compactionConcurrency: 0\n", "compactionConcurrency"},
		{"negative compaction concurrency", "storage:\n  pebble:\n    compactionConcurrency: -1\n", "compactionConcurrency"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			_, err := Load(s.writeConfig(tt.yaml))
			s.Require().ErrorContains(err, tt.want)
		})
	}
}

func (s *ConfigSuite) TestMinimumGRPCSendLimit() {
	cfg, err := Load(s.writeConfig("api:\n  grpc:\n    maxSendMessageSize: 90B\n"))
	s.Require().NoError(err)
	s.Equal(Size("90B"), cfg.API.GRPC.MaxSendMessageSize)
}

func (s *ConfigSuite) TestMemoryPebbleAndBolt() {
	for _, document := range []string{
		"storage:\n  engine: pebble\n  pebble:\n    mode: memory\n    dataDir: ''\n",
		"storage:\n  engine: bolt\n",
	} {
		_, err := Load(s.writeConfig(document))
		s.Require().NoError(err)
	}
}

func (s *ConfigSuite) writeConfig(document string) string {
	path := filepath.Join(s.T().TempDir(), "config.yaml")
	s.Require().NoError(os.WriteFile(path, []byte(document), 0600))
	return path
}
