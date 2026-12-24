# Local FutureQ benchmark

Source `f63e09244486883a2698946d2082a9664c2626d9` at `f63e09244486`. 0 working-tree files captured.
One standalone broker on one Docker host (aarch64, 8 CPUs). 4ary heap, 64 virtual shards, 4 shard workers.
5,000 messages/s for 30s with 200B payloads, 4 producers and 32 consumers.

| Latency (ms) | Mean | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Scheduled delivery lateness | 0.28 | -0.02 | 1.48 | 2.41 |
| Publish ACK | 9.19 | 12.69 | 15.78 | 19.76 |

Accepted 150,000/150,000 at 5,000.0 messages/s. Received 150,000, missing 0, duplicates 0.
Publish errors 0, queue drops 0, stream errors 0, reconnects 0, ACK send failures 0.
Definite scheduled deadline violations 26, possible violations 10.
Clock calibration valid: True. Early flags: 0. Benchmark client status: fail (exit 2).
Observed delivery p99 <50ms: yes.

| Broker | Received | Mean ms | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| futureq-bench-0:8443 | 150,000 | 0.28 | -0.02 | 1.48 | 2.41 |

Mean total broker CPU during publishing: **— cores**.

| Broker | Publish CPU cores | Publish GC cycles/s | Drain CPU cores | Drain GC cycles/s | Peak MiB | OOM events |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 2.245 | 1.847 | 1.831 | 0.196 | 333.0 | 0 |

CPU and GC rates use samples inside each phase. A short phase can lack two samples. Peak cgroup memory includes page cache.
Metric capture errors: 0.

| Broker | Candidate selection lateness ms | Due collection ms | Preload-ready collection ms | Prepare batch ms | Before gRPC send lateness ms | Read barrier ms |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 0.13 | 0.53 | 0.00 | 0.00 | 0.60 | — |

Stage means come from broker histogram deltas across the run. Stages use different observation populations.

[Client result](result.json) · [Resource and stage data](analysis.json) · [Raw receipts](samples.jsonl) · [Broker telemetry](observations.jsonl) · [Build provenance](provenance.json) · [Full benchmark configuration](config.json)
