# Local FutureQ benchmark

Source `f63e09244486883a2698946d2082a9664c2626d9` at `f63e09244486`. 0 working-tree files captured.
One standalone broker on one Docker host (aarch64, 8 CPUs). 4ary heap, 16 virtual shards, 2 shard workers.
5,000 messages/s for 30s with 200B payloads, 4 producers and 32 consumers.

| Latency (ms) | Mean | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Scheduled delivery lateness | 35786.11 | 35801.24 | 50221.60 | 52642.39 |
| Publish ACK | 10.16 | 5.52 | 19.60 | 21.81 |
| Receipt from consumer start | 865.40 | 879.29 | 1350.38 | 1391.67 |
| Delivery after eligible | 865.40 | 879.29 | 1350.38 | 1391.67 |

Prefilled 150,000 messages before starting consumers after a 25s hold. At least 150,000 were already due.
Drain took 1.42s at 105,344 receipts/s, including consumer registration.
Scheduled lateness includes the planned consumer hold. Delivery after eligible measures from the later of scheduled due time and consumer start.

Accepted 150,000/150,000 at 4,998.4 messages/s. Received 150,000, missing 0, duplicates 0.
Publish errors 0, queue drops 0, stream errors 0, reconnects 0, ACK send failures 0.
Definite scheduled deadline violations 150,000, possible violations 0.
Clock calibration valid: True. Early flags: 0. Benchmark client status: fail (exit 2).
Observed delivery p99 <50ms: no.

| Broker | Received | Mean ms | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| futureq-bench-0:8443 | 150,000 | 35786.11 | 35801.24 | 50221.60 | 52642.39 |

Mean total broker CPU during publishing: **— cores**.

| Broker | Publish CPU cores | Publish GC cycles/s | Drain CPU cores | Drain GC cycles/s | Peak MiB | OOM events |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 0.155 | 0.390 | — | — | 321.1 | 0 |

CPU and GC rates use samples inside each phase. A short phase can lack two samples. Peak cgroup memory includes page cache.
Metric capture errors: 0.

| Broker | Candidate selection lateness ms | Due collection ms | Preload-ready collection ms | Prepare batch ms | Before gRPC send lateness ms | Read barrier ms |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 35784.63 | 0.82 | 0.09 | 0.01 | 35786.25 | — |

Stage means come from broker histogram deltas across the run. Stages use different observation populations.

[Client result](result.json) · [Resource and stage data](analysis.json) · [Raw receipts](samples.jsonl) · [Broker telemetry](observations.jsonl) · [Build provenance](provenance.json) · [Full benchmark configuration](config.json)
