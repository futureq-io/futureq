# FutureQ thesis benchmark archive

This archive supports the measurements in *FutureQ: Design and Implementation of a fault tolerant distributed delayed queue*. The main comparison uses [FutureQ revision f63e09244486](https://github.com/futureq-io/futureq/commit/f63e09244486883a2698946d2082a9664c2626d9) and RabbitMQ 4.4.1.

- [Benchmark summary CSV](results/benchmark-summary.csv) lists the measured runs. The `comparison_selection` column identifies the runs shown in the paper. Empty values identify alternate profiles.
- [Load-sweep figure](results/load-sweep.pdf) shows the comparison at 30,000, 50,000, and 70,000 offered messages/s.
- [Run artifacts](runs/) include client results, effective run and broker settings, resource samples, and build provenance where available. `observations.jsonl.gz` contains cgroup telemetry. The pressure trials also include the recorded receipt samples. [The manifest](runs/publication.json) records the source run names for selected profiles and the sampled p99 for each 30-second offer window.
- [Supporting memtable experiment](supporting/memtable-study/) documents the earlier four-run study cited in Future Work. It records that study's separate FutureQ revision.

The sustained comparison offered 5,000 messages/s for 1,200 seconds. The pressure comparison used the same duration at each rate. In fixed-forwarding trials, `admission_limit_rps` is the maximum rate the client forwarded. The CSV separates withheld offers, publisher queue drops, confirmations, and unique receipts. For prefilled runs, the adjusted lateness uses the later of scheduled release and worker attachment.

Recorded host paths and the temporary RabbitMQ password use placeholders. Set them for your environment if you reuse the recorded container commands.

## Regenerate the summary and figure

From the root of this branch, use Python 3 and Matplotlib.

```sh
python3 -m venv .venv
.venv/bin/python -m pip install matplotlib
find runs -name observations.jsonl.gz -exec gzip -dk {} +
.venv/bin/python analysis/summarize.py runs --output build
.venv/bin/python analysis/render_results.py runs --output build
```

The scripts write the summary, figure, and LaTeX table inputs to `build/`. The manifests retain the revision and the latency-window data used for the figure.
