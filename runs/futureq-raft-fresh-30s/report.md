# Local FutureQ benchmark

Source `f63e09244486883a2698946d2082a9664c2626d9` at `f63e09244486`. 0 working-tree files captured.
Three fresh brokers on one Docker host (aarch64, 8 CPUs). 4ary heap, 32 virtual shards, 2 shard workers.
5,000 messages/s for 30s with 200B payloads, 4 producers and 32 consumers.

| Latency (ms) | Mean | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Scheduled delivery lateness | -0.18 | -0.30 | 1.05 | 2.05 |
| Publish ACK | 12.14 | 11.62 | 16.99 | 23.43 |

Accepted 150,000/150,000 at 5,000.0 messages/s. Received 150,000, missing 0, duplicates 0.
Publish errors 0, queue drops 0, stream errors 0, reconnects 0, ACK send failures 0.
Definite scheduled deadline violations 0, possible violations 0.
Clock calibration valid: True. Early flags: 0. Benchmark client status: fail (exit 2).
Observed delivery p99 <50ms: yes.

| Follower | Received | Mean ms | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| futureq-bench-1:8443 | 74,836 | -0.19 | -0.30 | 1.05 | 2.09 |
| futureq-bench-2:8443 | 75,164 | -0.18 | -0.29 | 1.04 | 2.00 |

Mean total broker CPU during publishing: **0.980 cores**.

| Broker | Publish CPU cores | Publish GC cycles/s | Drain CPU cores | Drain GC cycles/s | Peak MiB | OOM events |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 0.101 | 0.353 | 0.051 | 0.000 | 389.1 | 0 |
| futureq-bench-1 | 0.435 | 0.510 | 0.327 | 0.065 | 373.3 | 0 |
| futureq-bench-2 | 0.445 | 0.510 | 0.363 | 0.065 | 377.6 | 0 |

CPU and GC rates use samples inside each phase. A short phase can lack two samples. Peak cgroup memory includes page cache.
Metric capture errors: 0.

| Broker | Candidate selection lateness ms | Due collection ms | Preload-ready collection ms | Prepare batch ms | Before gRPC send lateness ms | Read barrier ms |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | — | — | — | — | — | 1.60 |
| futureq-bench-1 | 0.36 | 0.87 | 0.00 | 0.00 | 0.82 | 2.96 |
| futureq-bench-2 | 0.35 | 0.92 | 0.00 | 0.00 | 0.82 | 2.67 |

Stage means come from broker histogram deltas across the run. Stages use different observation populations.

[Client result](result.json) · [Resource and stage data](analysis.json) · [Raw receipts](samples.jsonl) · [Broker telemetry](observations.jsonl) · [Build provenance](provenance.json) · [Full benchmark configuration](config.json)
