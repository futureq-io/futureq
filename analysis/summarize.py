"""Assemble thesis tables and the load-sweep figure from benchmark results."""
import argparse
import csv
import datetime as dt
import json
import math
import os
import subprocess
from pathlib import Path

os.environ.setdefault("MPLBACKEND", "Agg")
from matplotlib import pyplot as plt

LABELS = {
    "standalone": "FutureQ standalone",
    "raft": "FutureQ Raft (R=3)",
    "rabbit-single": "RabbitMQ (R=1)",
    "rabbit-quorum": "RabbitMQ (R=3)",
}
ADMISSION_PEERS = {"standalone": "rabbit-single", "raft": "rabbit-quorum"}
SERIES = (
    ("futureq-standalone-limit-", "standalone", "#1d567e", "o"),
    ("futureq-raft-limit-", "raft", "#578fc1", "^"),
    ("rabbit-single-limit-", "rabbit-single", "#245e49", "D"),
    ("rabbit-quorum-limit-", "rabbit-quorum", "#5e9c83", "v"),
)


def timestamp(raw):
    return dt.datetime.fromisoformat(raw.replace("Z", "+00:00")).timestamp()


def observation_rows(run):
    with (run / "observations.jsonl").open() as source:
        for line in source:
            row = json.loads(line)
            yield {"broker": row} if "cgroup" in row else row


def io_counter(snapshot, field):
    values = []
    for line in snapshot["cgroup"].get("io.stat", "").splitlines():
        fields = dict(part.split("=", 1) for part in line.split()[1:])
        if field in fields:
            values.append(int(fields[field]))
    return sum(values) if values else None


def cpu_counter(snapshot):
    counters = dict(line.split() for line in snapshot["cgroup"].get("cpu.stat", "").splitlines())
    return int(counters["usage_usec"]) if "usage_usec" in counters else None


def measure_resources(run, data):
    start = timestamp(data.get("publish_started_at", data.get("publish_start")))
    end = timestamp(data.get("publish_stopped_at", data.get("publish_end")))
    by_node = {}
    memory_peak = (0, None, None)
    for row in observation_rows(run):
        active = {}
        for name, point in row.items():
            if "cgroup" in point and start <= timestamp(point["at"]) <= end:
                by_node.setdefault(name, []).append(point)
                active[name] = point
        if active.keys() == row.keys() and active:
            memory = [node["cgroup"].get("memory.current") for node in active.values()]
            if all(memory):
                total = sum(map(int, memory))
                if total > memory_peak[0]:
                    details = [dict(line.split() for line in node["cgroup"].get("memory.stat", "").splitlines())
                               for node in active.values()]
                    anonymous = sum(int(stat["anon"]) for stat in details) if all("anon" in stat for stat in details) else None
                    file_cache = sum(int(stat["file"]) for stat in details) if all("file" in stat for stat in details) else None
                    memory_peak = total, anonymous, file_cache

    def delta(read):
        measurements = []
        for points in by_node.values():
            if len(points) < 2:
                return []
            first, last = points[0], points[-1]
            before, after = read(first), read(last)
            duration = timestamp(last["at"]) - timestamp(first["at"])
            if before is None or after is None or after < before or duration <= 0:
                return []
            measurements.append((after - before, duration))
        return measurements

    cpu = delta(cpu_counter)
    reads = delta(lambda point: io_counter(point, "rbytes"))
    writes = delta(lambda point: io_counter(point, "wbytes"))
    footprint = []
    path = run / "disk-footprint.jsonl"
    if path.exists():
        with path.open() as stream:
            for line in stream:
                sample = json.loads(line)
                if start <= timestamp(sample["at"]) <= end and len(sample["allocated_bytes"]) == len(by_node):
                    footprint.append(sum(sample["allocated_bytes"].values()))
    mib, gib = 1024**2, 1024**3
    observation_gap = max(
        (timestamp(after["at"]) - timestamp(before["at"])
         for samples in by_node.values()
         for before, after in zip(samples, samples[1:])),
        default=None,
    )
    return {
        "cpu_cores": sum(diff / elapsed / 1e6 for diff, elapsed in cpu) if cpu else None,
        "io_coverage_s": min(elapsed for _, elapsed in writes) if writes else None,
        "largest_observation_gap_s": observation_gap,
        "memory_peak_sampled_mib": memory_peak[0] / mib if memory_peak[0] else None,
        "memory_anon_at_peak_mib": memory_peak[1] / mib if memory_peak[1] is not None else None,
        "memory_file_at_peak_mib": memory_peak[2] / mib if memory_peak[2] is not None else None,
        "disk_read_gib": sum(diff for diff, _ in reads) / gib if reads else None,
        "disk_written_gib": sum(diff for diff, _ in writes) / gib if writes else None,
        "disk_footprint_sampled_gib": max(footprint) / gib if footprint else None,
        "disk_footprint_samples": len(footprint),
    }


def admission_window_p99(run, data):
    sample_path = run / "samples.jsonl"
    bounds = list(data.get("clock_calibration", {}).values())
    if not sample_path.is_file() or not data.get("clock_valid") or len(bounds) != 1:
        return None
    offset = (bounds[0]["offset_lower_ms"] + bounds[0]["offset_upper_ms"]) / 2
    windows = [[], [], []]
    with sample_path.open() as stream:
        for line in stream:
            sample = json.loads(line)
            if sample["accepted"] and sample["received"]:
                window = sample["id"] * len(windows) // data["offered"]
                windows[window].append(sample["lateness_before_calibration_ms"] + offset)
    if not all(windows):
        return None
    return [sorted(window)[math.ceil(len(window) * 0.99) - 1] for window in windows]


def load_results(suite):
    publication = suite / "publication.json"
    window_p99 = {}
    retained_baselines = set()
    if publication.is_file():
        manifest = json.loads(publication.read_text())
        main_revision = manifest["revision"]
        window_p99 = manifest.get("p99_by_offer_window", {})
        retained_baselines = set(manifest.get("retained_pressure_baselines", ()))
    else:
        main_revision = subprocess.check_output(
            ["git", "rev-parse", "refs/heads/main"], cwd=Path(__file__).resolve().parent, text=True
        ).strip()
    rows = {}
    for run in sorted(suite.iterdir()):
        if not run.name.startswith(("futureq-", "rabbit-", "rabbitmq-")):
            continue
        # The study uses matched duration cohorts. Keep calibration, setup and
        # smoke tests in the raw archive, separate from the published results.
        if "-check-" in run.name or "-incomplete-" in run.name or run.name.endswith("-smoke"):
            continue
        result = run / "result.json"
        status = run / "client-state.json"
        if not result.is_file() or not status.is_file():
            continue
        try:
            data = json.loads(result.read_text())
            state = json.loads(status.read_text())
        except json.JSONDecodeError:
            continue
        if state["OOMKilled"] or state["ExitCode"] not in (0, 2):
            continue
        futureq = "sent" in data
        revision = ""
        if futureq:
            provenance = json.loads((run / "provenance.json").read_text())
            revision = provenance["revision"]
            if revision != main_revision or provenance["working_tree_files"]:
                raise ValueError(f"{run} was built from {revision}, expected clean main at {main_revision}")
        accepted = data["sent"] if futureq else data["accepted"]
        received = data["received_unique"]
        offered = data["offered"]
        admission_declined = data.get("admission_declined", 0)
        admission_limit = data.get("admission_limit_rps") or None
        if not 0 <= received <= accepted <= offered or data["missing"] != accepted - received:
            raise ValueError(f"Inconsistent counts in {result}")
        if not 0 <= admission_declined <= offered - accepted or (admission_declined and not admission_limit):
            raise ValueError(f"Inconsistent admission accounting in {result}")
        sys_rate = data["base_rate_rps"] if futureq else data["offered_rate"]
        dist = data["lateness_ms"] if futureq else data["delivery_lateness"]
        if dist["count"] > received:
            raise ValueError(f"Lateness sample count exceeds confirmed deliveries in {result}")
        clock_valid = data.get("clock_valid", True)
        lateness_available = clock_valid and dist["count"] > 0
        ack = data["publish_ack_ms"] if futureq else data["publish_batch_ack"]
        seconds = data["publish_duration_seconds"] if futureq else json.loads(
            (run / "config.json").read_text()
        )["workload"]["duration_s"]
        elapsed = data["elapsed_publish_seconds"] if futureq else (
            timestamp(data["publish_end"]) - timestamp(data["publish_start"])
        )
        wall_elapsed = (
            timestamp(data.get("publish_stopped_at", data.get("publish_end")))
            - timestamp(data.get("publish_started_at", data.get("publish_start")))
        )
        resources = measure_resources(run, data)
        if (seconds == 1200 and wall_elapsed - seconds > 60
                and (resources["largest_observation_gap_s"] or 0) > 60):
            print(f"Excluded interrupted sustained trial {run.name}")
            continue
        broker_memory_cap = None
        raft_log_backend = None
        if futureq and admission_limit:
            config = json.loads((run / "config.json").read_text())
            caps = {limit["Memory"] for name, limit in config["container_limits"].items()
                    if name.startswith("futureq-bench-")}
            if len(caps) == 1:
                broker_memory_cap = caps.pop() / 1024**2
            node = config["broker_environment"]["futureq-bench-0"]
            if node["FUTUREQ_CLUSTER_ENABLED"] == "true":
                raft_log_backend = node.get("FUTUREQ_CLUSTER_RAFT_LOGDB_BACKEND", "pebble")
        rabbit_conf = run / "rabbitmq.conf"
        wal_limit_mib = None
        if not futureq and rabbit_conf.is_file():
            for line in rabbit_conf.read_text().splitlines():
                key, _, value = line.partition("=")
                if key.strip() == "quorum_queue.wal_max_size_bytes":
                    wal_limit_mib = int(value.strip()) / 1024**2
                    break
        rows[run.name] = {
            "run": run.name, "revision": revision, "offer_s": seconds, "offer_rate": sys_rate, "offered": offered,
            "admission_limit_rps": admission_limit, "admission_declined": admission_declined,
            "admission_shape": data.get("admission_shape", "whole batches") if admission_limit else None,
            "admission_window_p99_ms": admission_window_p99(run, data)
            if admission_limit and (sys_rate, seconds) == (70000, 90) else None,
            "p99_by_offer_window": window_p99.get(run.name),
            "retained_pressure_baseline": run.name in retained_baselines,
            "admission_broker_memory_cap_mib": broker_memory_cap,
            "raft_log_backend": raft_log_backend,
            "rabbit_wal_limit_mib": wal_limit_mib,
            "topic_count": data.get("topic_count", 1) if futureq else None,
            "publish_elapsed_s": elapsed, "publish_wall_elapsed_s": wall_elapsed,
            "accepted": accepted, "received": received,
            "missing": data["missing"], "duplicates": data["duplicates"],
            "accept_rate": data["accepted_rate_rps"] if futureq else data["accepted_rate"],
            "client_drops": data["offer_queue_drops"] if futureq else data["client_queue_drops"],
            "clock_valid": clock_valid, "p50_ms": dist["p50_ms"] if lateness_available else None,
            "p95_ms": dist["p95_ms"] if lateness_available else None,
            "p99_ms": dist["p99_ms"] if lateness_available else None,
            "ack_p99_ms": ack.get("p99_ms") if ack["count"] > 0 else None, "late_samples": dist["count"],
            "consumer_reconnects": data.get("consumer_reconnects"),
            "futureq_definite_early": data.get("early"),
            "futureq_deadline_violations": data.get("deadline_violations"),
            "comparator_early_over_1ms": data.get("early_over_1ms"),
            "comparator_past_50ms": data.get("lateness_over_50ms"),
            "cpu_us_per_confirmation": None,
            "write_bytes_per_confirmation": None,
            "client_exit": state["ExitCode"],
            "unconfirmed": data.get("unconfirmed"),
            "unconfirmed_receipts": data.get("unconfirmed_deliveries", data.get("observed_unacknowledged")),
            "prefill_due_lower": data.get("backlog_due_at_consumer_start_lower_bound"),
            "prefill_adjusted_p99": data.get("delivery_after_eligible_ms", {}).get("p99_ms"),
            "prefill_drain_seconds": data["drain_seconds"] if data.get("prefill") else None,
            **resources,
        }
        row = rows[run.name]
        if row["accept_rate"] > 0 and row["cpu_cores"] is not None:
            row["cpu_us_per_confirmation"] = 1e6 * row["cpu_cores"] / row["accept_rate"]
        if row["accept_rate"] > 0 and row["io_coverage_s"] and row["disk_written_gib"] is not None:
            row["write_bytes_per_confirmation"] = (
                row["disk_written_gib"] * 1024**3 / row["io_coverage_s"] / row["accept_rate"]
            )
    return rows


def number(value, digits=0):
    return "--" if value is None else f"{value:,.{digits}f}"


def replica_count(mode):
    return 3 if mode in ("raft", "jetstream-r3", "rabbit-quorum") else 1


def ranked_value(row, peers, key, digits=0, *, higher=False):
    value = row[key]
    formatted = number(value, digits)
    if value is None:
        return formatted
    best = max if higher else min
    benchmark = best(peer[key] for peer in peers if peer[key] is not None)
    return rf"\textbf{{{formatted}}}" if formatted == number(benchmark, digits) else formatted


def delivery_rank(row):
    p99 = row["p99_ms"] if row["p99_ms"] is not None else float("inf")
    cpu = row["cpu_cores"] if row["cpu_cores"] is not None else float("inf")
    return (-row["received"], -row["accepted"], row["duplicates"], p99, cpu)


def sustained_comparison(rows):
    reports = {
        "standalone": ("futureq-standalone", "futureq-tuned-standalone",
                       "futureq-tuned-standalone-latency", "futureq-tuned-standalone-latency-capped",
                       "futureq-tuned-standalone-light"),
        "raft": ("futureq-raft", "futureq-tuned-raft-capped", "futureq-tuned-raft-tight-896",
                 "futureq-tuned-raft-tight-768", "futureq-tuned-raft-tight-640", "futureq-tuned-raft-light"),
        "rabbit-single": ("rabbitmq-single",),
        "rabbit-quorum": tuple(name for name in rows if name.startswith("rabbitmq-quorum-")),
    }
    comparison = {}
    resource_keys = ("cpu_cores", "memory_peak_sampled_mib", "disk_written_gib")
    for mode, names in reports.items():
        candidates = [rows[name] for name in names if name in rows]
        if not candidates:
            continue
        preferred = min(candidates, key=delivery_rank)
        if mode in ("standalone", "raft"):
            baseline = candidates[0]
            efficient = [row for row in candidates
                         if row["received"] == row["offered"] and not row["duplicates"]
                         and row["p99_ms"] is not None and row["p99_ms"] < 20
                         and all(row[k] is not None and baseline[k] for k in resource_keys)]
            if efficient:
                preferred = min(efficient, key=lambda row: (
                    math.prod(row[k] / baseline[k] for k in resource_keys), row["p99_ms"]
                ))
        comparison[mode] = preferred
    return comparison


def pressure_comparison(rows):
    reports = {}
    for prefix, mode, _, _ in SERIES:
        candidates = [row for name, row in rows.items() if name.startswith(prefix)]
        if mode in ("standalone", "raft"):
            candidates.extend(row for name, row in rows.items()
                              if name.startswith(f"futureq-tuned-{mode}-throughput-"))
        if mode == "standalone":
            candidates.extend(row for name, row in rows.items()
                              if name.startswith("futureq-tuned-standalone-highrate-matched-"))
        rates = sorted({row["offer_rate"] for row in candidates})
        reports[mode] = [min((row for row in candidates if row["offer_rate"] == rate),
                             key=delivery_rank) for rate in rates]
    names = {
        "standalone": "futureq-standalone", "raft": "futureq-raft",
        "rabbit-single": "rabbit-single", "rabbit-quorum": "rabbit-quorum",
    }
    cohorts = ((30000, 90), (70000, 90), (30000, 1200), (50000, 1200), (70000, 1200))
    for rate, duration in cohorts:
        cohort = {mode: rows.get(f"{name}-extended-{rate}-{duration}s") for mode, name in names.items()}
        for pair in (("standalone", "rabbit-single"), ("raft", "rabbit-quorum")):
            if not all(cohort[mode] for mode in pair):
                continue
            for mode in pair:
                observation = cohort[mode]
                prefix = f"{names[mode]}-extended-{rate}-{duration}s-"
                candidates = [row for name, row in rows.items() if name.startswith(prefix)
                              and row["clock_valid"] and row["offer_rate"] == rate and row["offer_s"] == duration]
                matching = [point for point in reports[mode] if point["offer_rate"] != rate]
                best = min((observation, *candidates), key=delivery_rank)
                reports[mode] = sorted([*matching, best], key=lambda point: point["offer_rate"])
    return reports


def backlog_comparison(rows):
    results = {}
    for mode in ("standalone", "raft", "rabbit-single", "rabbit-quorum"):
        stem = f"futureq-{mode}" if mode in ("standalone", "raft") else mode
        fresh = rows.get(f"{stem}-fresh-30s")
        cases = [row for name, row in rows.items()
                 if name.startswith(f"{stem}-prefilled-") and row["offer_rate"] == 5000
                 and row["offer_s"] == 30 and row["clock_valid"] and row["prefill_adjusted_p99"] is not None]
        best = min(cases, key=lambda row: (
            -row["received"], -row["accepted"], row["duplicates"],
            row["prefill_adjusted_p99"] if row["prefill_adjusted_p99"] is not None else float("inf"),
        )) if cases else None
        results[mode] = (fresh, best)
    return results


def render_tables(rows, target):
    sustained = sustained_comparison(rows)
    sustained_peers = {
        replicas: [row for mode, row in sustained.items() if replica_count(mode) == replicas]
        for replicas in (1, 3)
    }
    out = [
        r"\begin{table*}[t]",
        r"\centering",
        r"\caption{Sustained 1,200-second runs at 5,000 offered messages/s}",
        r"\label{tab:sustained}",
        r"\begin{tabular}{@{}lrrrrrrrr@{}}",
        r"\toprule",
        r"Configuration & Confirmed & Received & Duplicates & Confirmed/s & Late p50 & Late p95 & Late p99 & ACK p99 \\",
        r"& & & & & (ms) & (ms) & (ms) & (ms) \\",
        r"\midrule",
    ]
    for mode, row in sustained.items():
        peers = sustained_peers[replica_count(mode)]
        counts = [ranked_value(row, peers, key, higher=key != "duplicates")
                  for key in ("accepted", "received", "duplicates", "accept_rate")]
        timings = [ranked_value(row, peers, key, 2)
                   for key in ("p50_ms", "p95_ms", "p99_ms", "ack_p99_ms")]
        out.append(" & ".join([LABELS[mode], *counts, *timings]) + r" \\")
    out += [r"\bottomrule", r"\end{tabular}", r"\end{table*}"]
    (target / "sustained-table.tex").write_text("\n".join(out) + "\n")

    resources = [
        r"\begin{table*}[t]",
        r"\centering",
        r"\caption{Broker resource use during sustained publishing at 5,000 messages/s}",
        r"\label{tab:resources}",
        r"\begin{tabular}{@{}lrrrrrrr@{}}",
        r"\toprule",
        r"Configuration & CPU & Peak RAM & Reads & Writes & Peak volume & CPU time & Written \\",
        r" & (cores) & (MiB) & (GiB) & (GiB) & (GiB) & (µs/conf.) & (B/conf.) \\",
        r"\midrule",
    ]
    for mode, row in sustained.items():
        peers = sustained_peers[replica_count(mode)]
        values = [ranked_value(row, peers, key, digits) for key, digits in (
            ("cpu_cores", 2), ("memory_peak_sampled_mib", 0), ("disk_read_gib", 2),
            ("disk_written_gib", 2), ("disk_footprint_sampled_gib", 2),
            ("cpu_us_per_confirmation", 0), ("write_bytes_per_confirmation", 0),
        )]
        resources.append(" & ".join([LABELS[mode], *values]) + r" \\")
    resources += [r"\bottomrule", r"\end{tabular}", r"\end{table*}"]
    (target / "resources-table.tex").write_text("\n".join(resources) + "\n")

    prefilled = [
        r"\begin{table*}[t]",
        r"\centering",
        r"\caption{Fresh-store and prefilled trials at 5,000 messages/s for 30 seconds}",
        r"\label{tab:backlog}",
        r"\begin{tabular}{@{}llrrrrr@{}}",
        r"\toprule",
        r"Configuration & Scenario & Accepted & Received & Due at attach (lower bound) & Eligible-to-receipt p99 (ms) & Drain (s) \\",
        r"\midrule",
    ]
    backlog = backlog_comparison(rows)
    for mode, pair in backlog.items():
        for index, (scenario, row) in enumerate(zip(("Fresh", "Prefilled"), pair)):
            if row:
                peers = [other[index] for other_mode, other in backlog.items()
                         if replica_count(other_mode) == replica_count(mode) and other[index]]
                latency_key = "p99_ms" if scenario == "Fresh" else "prefill_adjusted_p99"
                prefilled.append(" & ".join([
                    LABELS[mode], scenario, ranked_value(row, peers, "accepted", higher=True),
                    ranked_value(row, peers, "received", higher=True), number(row["prefill_due_lower"]),
                    ranked_value(row, peers, latency_key, 2), ranked_value(row, peers, "prefill_drain_seconds", 2)
                ]) + r" \\")
    prefilled += [r"\bottomrule", r"\end{tabular}", r"\end{table*}"]
    (target / "backlog-table.tex").write_text("\n".join(prefilled) + "\n")


def admission_comparison(rows, pressure):
    results = {}
    for mode, rabbit_mode in ADMISSION_PEERS.items():
        pairs = []
        peers = {row["offer_rate"]: row for row in pressure[rabbit_mode]}
        for rate, duration in ((50000, 1200), (70000, 90)):
            candidates = [
                row for name, row in rows.items()
                if name.startswith(f"futureq-{mode}-admission-")
                and row["admission_limit_rps"] and row["p99_ms"] is not None
                and (row["offer_rate"], row["offer_s"]) == (rate, duration)
            ]
            rabbit = peers.get(rate)
            if not candidates or not rabbit or rabbit["p99_ms"] is None:
                continue
            selected = min(candidates, key=lambda row: (
                row["received"] != row["accepted"], row["duplicates"] > 0,
                row["p99_ms"] >= rabbit["p99_ms"], row["received"] < rabbit["received"],
                row["p99_ms"], -row["received"],
            ))
            pairs.append((selected, rabbit))
        if pairs:
            results[mode] = pairs
    return results


def selected_pressure_comparison(pressure, admission):
    replacements = {
        (mode, row["offer_rate"], row["offer_s"]): row
        for mode, pairs in admission.items() for row, _ in pairs
    }
    return {
        mode: [replacements.get((mode, row["offer_rate"], row["offer_s"]), row) for row in series]
        for mode, series in pressure.items()
    }


def render_figure(rows, target):
    baseline = pressure_comparison(rows)
    if not any(baseline.values()):
        return
    admission = admission_comparison(rows, baseline)
    pressure = selected_pressure_comparison(baseline, admission)
    window_series = {
        (row["offer_rate"], mode): row["p99_by_offer_window"]
        for mode, series in pressure.items()
        for row in series
        if row["p99_by_offer_window"]
    }
    window_rates = sorted({rate for rate, _ in window_series})
    fig = plt.figure(figsize=(6.9, 3.85 if window_rates else 2.6))
    sections = fig.add_gridspec(2 if window_rates else 1, 1)
    sweep = sections[0].subgridspec(1, 2)
    axes = [fig.add_subplot(cell) for cell in sweep]
    timelines = {}
    if window_rates:
        grid = sections[1].subgridspec(1, len(window_rates), wspace=0.16)
        for rate, cell in zip(window_rates, grid):
            shared = timelines[window_rates[0]] if timelines else None
            timelines[rate] = fig.add_subplot(cell, sharey=shared)
    for _, label, color, marker in SERIES:
        matching = pressure[label]
        if not matching:
            continue
        offered = [row["offer_rate"] / 1000 for row in matching]
        delivered = [row["received"] / row["offer_s"] / 1000 for row in matching]
        p99 = [row["p99_ms"] for row in matching]
        fmt = {"marker": marker, "color": color, "linewidth": 1, "markersize": 3.5}
        axes[0].plot(offered, delivered, label=LABELS[label], **fmt)
        axes[1].plot(offered, p99, **fmt)
        for rate, timeline in timelines.items():
            samples = window_series.get((rate, label), [])
            if samples:
                timeline.plot([(point["start_s"] + 15) / 60 for point in samples],
                              [point["p99_ms"] for point in samples], **fmt)
    test_rates = sorted({row["offer_rate"] / 1000 for series in pressure.values() for row in series})
    axes[0].plot(test_rates, test_rates, color="0.55", linestyle=":", linewidth=0.8)
    axes[0].set_ylabel("Delivered (thousand/s)", fontsize=9)
    axes[0].set_ylim(bottom=0)
    axes[1].set_ylabel("p99 lateness (ms)", fontsize=9)
    axes[1].set_yscale("symlog", linthresh=1)
    for ax in axes:
        ax.set_xlabel("Offered rate (thousand/s)", fontsize=9)
        ax.set_xticks(test_rates)
    for index, (rate, timeline) in enumerate(timelines.items()):
        timeline.set_title(f"{rate:,} offers/s", fontsize=9)
        timeline.set_yscale("symlog", linthresh=1)
        timeline.set_xlim(0, 20)
        timeline.set_xticks([0, 5, 10, 15, 20])
        if index == 0:
            timeline.set_ylabel("Sampled p99 (ms)", fontsize=9)
        else:
            timeline.tick_params(labelleft=False)
    if timelines:
        timelines[window_rates[len(window_rates) // 2]].set_xlabel("Minutes since start of offers", fontsize=9)
    for ax in fig.axes:
        ax.tick_params(labelsize=8)
        ax.grid(True, color="0.9", linewidth=0.45)
        ax.spines[["top", "right"]].set_visible(False)
    handles, labels = axes[0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="lower center", ncol=2, frameon=False, fontsize=7)
    fig.tight_layout(rect=(0, 0.11 if window_series else 0.16, 1, 1))
    fig.savefig(target / "load-sweep.pdf")
    plt.close(fig)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("suite", type=Path)
    parser.add_argument("--output", type=Path, default=Path(__file__).resolve().parent)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    runs = load_results(args.suite)
    if runs:
        baseline = pressure_comparison(runs)
        pressure = selected_pressure_comparison(baseline, admission_comparison(runs, baseline))
        selected = {row["run"]: "sustained" for row in sustained_comparison(runs).values()}
        selected.update({row["run"]: "pressure" for series in pressure.values()
                         for row in series})
        selected.update({row["run"]: "backlog" for pair in backlog_comparison(runs).values()
                         for row in pair if row})
        exported = [{**row, "comparison_selection": selected.get(row["run"], "")}
                    for row in runs.values()]
        with (args.output / "benchmark-summary.csv").open("w") as stream:
            writer = csv.DictWriter(stream, fieldnames=list(exported[0]))
            writer.writeheader()
            writer.writerows(exported)
        render_tables(runs, args.output)
        render_figure(runs, args.output)
    print(f"Read {len(runs)} completed runs from {args.suite}")
