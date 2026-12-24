# Standalone FutureQ memtable experiment

On `main` at `7975729`, reducing the Pebble memtable from 128 MiB to 8 MiB raised compaction output from approximately 39 to 582–593 bytes per delivery and raised delivery p99 in both repetitions. All four trials accepted and received 2,250,000 messages each, with zero missing messages, duplicates, publish errors, or consumer ACK send failures. Completion in this report means client receipt and ACK transport.

## Setup

Four serial trials at 50,000 offered messages/s for 45 seconds. Each used a fresh Docker broker and volume, 200-byte payloads, the stock benchmark's seeded delay generator, four producers, 32 consumers, 64 virtual shards, four shard workers, a one-second preload horizon, a 128 MiB configured Pebble cache, two concurrent compactions, and WAL enabled with a 10 ms minimum sync interval. The broker limit was six cores and 4,608 MiB. The trial order was 128, 8, 8, 128 MiB. Broker logging was set to INFO in all four trials to collect stock Pebble events. The `futureq-bench` client used the same direct standalone subscription adaptation as the archived run. The broker and client both matched the archived binary SHA-256 hashes. The comparison checks verified that only the configured memtable differed between the matrix arms.

## Measurements

| Trial | Memtable | Delivery p99 / p99.9 (ms) | Post-warmup due p99 (ms) | Publish ACK p99 (ms) | Flushes | Compactions | Compaction output B/delivery | Application scanned keys/gRPC send |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| [01](01-128MiB/report.md) | 128 MiB | 98.74 / 121.05 | 84.60 | 41.12 | 8 | 14 | 38.9 | 8.15 |
| [02](02-8MiB/report.md) | 8 MiB | 345.58 / 402.32 | 351.58 | 26.74 | 142 | 92 | 593.0 | 21.64 |
| [03](03-8MiB/report.md) | 8 MiB | 198.80 / 218.08 | 206.88 | 23.03 | 142 | 85 | 581.6 | 22.84 |
| [04](04-128MiB/report.md) | 128 MiB | 32.59 / 62.36 | 41.86 | 24.85 | 8 | 14 | 38.8 | 8.04 |

| Trial | Peak due and unreceived (100 ms samples) | Cgroup writes (GiB) | Peak cgroup memory (MiB) | Post-warmup CPU (cores) | Definite 50 ms misses |
| --- | ---: | ---: | ---: | ---: | ---: |
| 01 | 5,858 | 1.05 | 1,460 | 3.83 | 107,414 |
| 02 | 20,634 | 2.27 | 483 | 2.96 | 609,838 |
| 03 | 10,673 | 2.25 | 439 | 3.00 | 597,416 |
| 04 | 2,874 | 1.05 | 1,468 | 3.84 | 4,157 |

The 8 MiB arm wrote roughly 15× as many compaction bytes per delivery and accounted for about 2.1× the cgroup write bytes. Application-level scan work increased from roughly eight to 22 keys per gRPC send. The smaller setting used less peak memory and fewer broker CPU cores over the post-warmup window. Pebble logged no write stalls in any of the four trials, and the cgroup counters attributed no device reads during the sampled interval. Those observations make a write-stall or physical-read explanation for this comparison unlikely. The 8 MiB tail episodes appeared at different points in the two runs despite regular flushes and compactions throughout publication. Increased scan work is a lead. Isolating it from cache residency, background writes, and dispatcher scheduling requires additional measurements.

The experiment varies flush cadence and memory footprint together, including Pebble’s reservation of configured cache capacity for memtables. The delivery tail varied substantially within each arm. The deadline generator was held fixed, and the stock logs contain job counts and sizes rather than per-window SSTable coverage. The next controlled comparison should hold flush cadence fixed and vary how the same deadlines are distributed across generations, using the existing temporal trace harness on `main`.

### Metric definitions

- Delivery lateness is calibrated client receipt time minus broker-scheduled eligibility. Post-warmup delivery percentiles use messages due from second 20 through publish stop, including receipts that arrived after publish stop. The due backlog counts accepted messages that were eligible and had yet to reach the client, at 100 ms resolution.
- Compaction output is estimated from the rounded byte sizes in stock Pebble event logs through the end of client drain. Trivial moves are counted as jobs and excluded from output bytes. No moves were logged in these runs. This is separate from total device writes and excludes WAL and flush writes. The measurement boundary is natural drain, so any work beyond that boundary falls outside the byte totals.
- Cgroup I/O is the observed device-counter delta from the pre-publish sample to the last sample at or before drain end. Peak cgroup memory includes the page cache. The application scan metric counts keys presented to FutureQ before any attribution to Pebble internal keys, seeks, or blocks.
- The 50 ms assertion is per message and incorporates clock uncertainty. The client can report benchmark failure even when p99 is under 50 ms, as it did in trial 04 and in the 10k/s pilot.

[Matrix CSV](matrix.csv) · [Trial timelines](trial-timelines.png) · [Comparison checks](comparison-checks.json)
