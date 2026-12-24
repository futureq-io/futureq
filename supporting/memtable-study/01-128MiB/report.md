# Local FutureQ benchmark

Source `7975729267c475c65cf8c670d68df9285ae5897a` at `7975729267c4`. 0 working-tree files captured.
One fresh standalone broker with Pebble WAL enabled on one Docker host (aarch64, 8 CPUs). 4ary heap, 64 virtual shards, 4 shard workers.
50,000 messages/s for 45s with 200B payloads, 4 producers and 32 consumers.

| Latency (ms) | Mean | p50 | p95 | p99 |
|---|---:|---:|---:|---:|
| Scheduled delivery lateness | 7.52 | 1.41 | 48.98 | 98.74 |
| Publish ACK | 13.36 | 15.10 | 23.56 | 41.12 |

Accepted 2,250,000/2,250,000 at 49,999.5 messages/s. Received 2,250,000, missing 0, duplicates 0.
Publish errors 0, queue drops 0, stream errors 0, reconnects 0, ACK send failures 0.
Definite scheduled deadline violations 107,414, possible violations 5,576.
Clock calibration valid: True. Early flags: 0. Benchmark client status: fail (exit 2).
Observed delivery p99 <50ms: no.

| Broker | Received | Mean ms | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| futureq-bench-0:8443 | 2,250,000 | 7.52 | 1.41 | 48.98 | 98.74 |

Mean total broker CPU during publishing: **— cores**.

| Broker | Publish CPU cores | Publish GC cycles/s | Drain CPU cores | Drain GC cycles/s | Peak MiB | OOM events |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 3.606 | 6.226 | 3.531 | 12.171 | 1460.5 | 0 |

CPU and GC rates use samples inside each phase. A short phase can lack two samples. Peak cgroup memory includes page cache.
Metric capture errors: 0.

| Broker | Candidate selection lateness ms | Due collection ms | Preload-ready collection ms | Prepare batch ms | Before gRPC send lateness ms | Read barrier ms |
|---|---:|---:|---:|---:|---:|---:|
| futureq-bench-0 | 6.23 | 2.08 | 0.08 | 0.01 | 8.17 | — |

Stage means come from broker histogram deltas across the run. Stages use different observation populations.

[Client result](result.json) · [Resource and stage data](analysis.json) · [Raw receipts](samples.jsonl) · [Broker telemetry](observations.jsonl) · [Build provenance](provenance.json) · [Full benchmark configuration](config.json)
