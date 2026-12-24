# Local FutureQ benchmark

Source `f63e09244486883a2698946d2082a9664c2626d9` at `f63e09244486`. 0 working-tree files captured.
Three fresh brokers on one Docker host (aarch64, 8 CPUs). 4ary heap, 128 virtual shards, 12 shard workers.
5,000 messages/s for 30s with 200B payloads, 4 producers and 32 consumers.

| Latency (ms) | Mean | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Scheduled delivery lateness | 35767.71 | 35784.87 | 50377.58 | 52882.42 |
| Publish ACK | 15.35 | 15.51 | 22.57 | 24.61 |
| Receipt from consumer start | 870.78 | 872.00 | 1407.53 | 1448.59 |
| Delivery after eligible | 870.78 | 872.00 | 1407.53 | 1448.59 |

Prefilled 150,000 messages before starting consumers after a 25s hold. At least 150,000 were already due.
Drain took 1.52s at 98,519 receipts/s, including consumer registration.
Scheduled lateness includes the planned consumer hold. Delivery after eligible measures from the later of scheduled due time and consumer start.

Accepted 150,000/150,000 at 4,999.8 messages/s. Received 150,000, missing 0, duplicates 0.
Publish errors 0, queue drops 0, stream errors 0, reconnects 0, ACK send failures 0.
Definite scheduled deadline violations 150,000, possible violations 0.
Clock calibration valid: True. Early flags: 0. Benchmark client status: fail (exit 2).
Observed delivery p99 <50ms: no.

| Follower | Received | Mean ms | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| futureq-bench-1:8443 | 74,789 | 35798.28 | 35793.22 | 50405.51 | 52881.38 |
| futureq-bench-2:8443 | 75,211 | 35737.31 | 35779.86 | 50349.59 | 52884.38 |

Mean total broker CPU during publishing: **0.364 cores**.

| Broker | Publish CPU cores | Publish GC cycles/s | Drain CPU cores | Drain GC cycles/s | Peak MiB | OOM events |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 0.157 | 0.313 | — | — | 407.8 | 0 |
| futureq-bench-1 | 0.102 | 0.274 | — | — | 401.3 | 0 |
| futureq-bench-2 | 0.105 | 0.235 | — | — | 399.0 | 0 |

CPU and GC rates use samples inside each phase. A short phase can lack two samples. Peak cgroup memory includes page cache.
Metric capture errors: 0.

| Broker | Candidate selection lateness ms | Due collection ms | Preload-ready collection ms | Prepare batch ms | Before gRPC send lateness ms | Read barrier ms |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | — | — | — | — | — | 2.39 |
| futureq-bench-1 | 35796.62 | 1.29 | 0.08 | 0.00 | 35798.73 | 4.03 |
| futureq-bench-2 | 35735.63 | 1.32 | 0.08 | 0.00 | 35737.62 | 3.87 |

Stage means come from broker histogram deltas across the run. Stages use different observation populations.

[Client result](result.json) · [Resource and stage data](analysis.json) · [Raw receipts](samples.jsonl) · [Broker telemetry](observations.jsonl) · [Build provenance](provenance.json) · [Full benchmark configuration](config.json)
