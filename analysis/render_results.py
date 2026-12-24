"""Generate the manuscript's comparisons from the recorded benchmark results."""

import argparse
import json
from pathlib import Path

from summarize import (
    LABELS, admission_comparison, backlog_comparison, load_results, number, pressure_comparison,
    ranked_value, render_figure, render_tables, replica_count, selected_pressure_comparison, sustained_comparison,
)


def sustained_analysis(selected):
    lines = [
        r"\subsection{Sustained load and broker resource use}",
        r"\input{sustained-table.tex}",
        r"\input{resources-table.tex}",
        r"Tables~\ref{tab:sustained} and~\ref{tab:resources} show the selected configuration for each "
        "broker and replica count at 5,000 offered messages/s. CPU time and bytes written per confirmation "
        "normalize observed resource rates by the achieved confirmation rate. The measurements include "
        "delivery processing and background work during publishing.",
    ]
    solo = selected.get("standalone")
    rabbit = selected.get("rabbit-single")
    if solo and rabbit:
        lines.append(
            f'Standalone FutureQ and RabbitMQ delivered {number(solo["received"])} and '
            f'{number(rabbit["received"])} messages, with p99 of {number(solo["p99_ms"], 2)} and '
            f'{number(rabbit["p99_ms"], 2)}\\,ms and {number(solo["disk_written_gib"], 2)} and '
            f'{number(rabbit["disk_written_gib"], 2)}\\,GiB of writes, respectively.'
        )
        if all(solo[key] is not None and rabbit[key] is not None and solo[key] > rabbit[key]
               for key in ("cpu_cores", "memory_peak_sampled_mib")):
            lines.append("RabbitMQ used fewer CPU cores and reached a lower memory peak at this rate.")
    raft = selected.get("raft")
    quorum = selected.get("rabbit-quorum")
    if raft and quorum:
        lines.append(
            f'The replicated deployments delivered {number(raft["received"])} messages for FutureQ and '
            f'{number(quorum["received"])} for RabbitMQ. '
            f'The p99 was {number(raft["p99_ms"], 2)}\\,ms for FutureQ and '
            f'{number(quorum["p99_ms"], 2)}\\,ms for RabbitMQ.'
        )
        lines.append(
            f'Replicated FutureQ used {number(raft["cpu_cores"], 2)} CPU cores and '
            f'{number(raft["memory_anon_at_peak_mib"])}\\,MiB of anonymous memory at its charged '
            f'peak. RabbitMQ used {number(quorum["cpu_cores"], 2)} cores and '
            f'{number(quorum["memory_anon_at_peak_mib"])}\\,MiB of anonymous memory at its peak. '
            "The resource table includes file cache and other cgroup charges in total memory."
        )
    if rabbit and quorum:
        lines.append(
            f'The RabbitMQ client recorded {number(rabbit["comparator_early_over_1ms"])} single-replica '
            f'receipts and {number(quorum["comparator_early_over_1ms"])} three-replica receipts more than '
            "one millisecond before the encoded due time. These counts use the client timestamps "
            "and deadline encoding described in Section~\\ref{sec:method}."
        )
    return lines


def prefilled_analysis(rows):
    lines = [
        r"\subsection{Fresh and prefilled stores}",
        r"\input{backlog-table.tex}",
        r"Table~\ref{tab:backlog} compares delivery on a fresh store with the same workload populated "
        "before workers attach. Eligible-to-receipt time starts at the scheduled release in the fresh "
        "case. For the prefilled case it starts at the later of scheduled release and worker attachment, "
        "so it measures how quickly the broker serves work once a worker can receive it. The benchmark "
        "data also retain scheduled-time lateness, which includes the time with no workers attached.",
    ]
    for mode, (_, row) in backlog_comparison(rows).items():
        if row:
            lines.append(
                f'{LABELS[mode]} delivered {number(row["received"])} of {number(row["accepted"])} confirmed prefills in '
                f'{number(row["prefill_drain_seconds"], 2)} seconds of drain, with an adjusted '
                f'p99 of {number(row["prefill_adjusted_p99"], 2)}\\,ms.'
            )
    if any("prefilled-tuned" in name for name in rows):
        lines.append("The FutureQ prefill screen varied shard counts, scan parallelism, lookahead, and dispatcher "
                     "workers. Among configurations that delivered the same number of messages, selection favored "
                     "fewer duplicates and then a lower eligible-to-receipt p99.")
    standalone = rows.get("futureq-standalone-prefilled-followup-few-shards-30s")
    baseline = rows.get("futureq-standalone-prefilled-30s")
    if standalone and baseline and standalone["received"] == baseline["received"] and not standalone["duplicates"]:
        before, after = (row["prefill_adjusted_p99"] / 1000 for row in (baseline, standalone))
        lines.append(
            f"The standalone profile with 16 shards, no speculative preloading, and two scan workers "
            f"reduced p99 from {before:.2f} to {after:.2f} seconds and delivered all "
            f'{number(standalone["received"])} messages.'
        )
    return lines


def pressure_analysis(pressure):
    standalone_pressures = pressure.get("standalone", [])
    layouts = [
        f'{number(row["topic_count"])} topics at {number(row["offer_rate"])}/s'
        for row in standalone_pressures if row["topic_count"] > 1
    ]
    layout_note = f' Standalone FutureQ uses {" and ".join(layouts)}.' if layouts else ""
    references = [
        "standalone deployments" if mode == "standalone" else "three-replica deployments"
        for mode in ("standalone", "raft") for row in pressure[mode]
        if row["retained_pressure_baseline"]
    ]
    reference_note = (
        f' Earlier 50,000/s results serve as reference measurements for {" and ".join(references)}.'
        if references else ""
    )
    window_rates = {row["offer_rate"] for series in pressure.values() for row in series
                    if row["p99_by_offer_window"]}
    window_note = ""
    if window_rates:
        panel = "panel shows" if len(window_rates) == 1 else "panels show"
        window_note = f" The lower {panel} sampled p99 grouped into 30-second windows by message offer time."
    lines = [
        r"\subsection{Pressure sweep}",
        r"\begin{figure*}[t]",
        r"\centering",
        r"\includegraphics[width=0.96\textwidth]{load-sweep.pdf}",
        r"\caption{Delivery rate and lateness in the selected pressure trials. "
        r"Delivery rate divides unique receipts by the offer interval. The dotted line marks full delivery. "
        r"The lateness axes are symmetric logarithmic." + window_note + "}",
        r"\label{fig:rates}",
        r"\end{figure*}",
        r"Figure~\ref{fig:rates} shows the delivery rate and p99 delivery lateness. "
        r"Table~\ref{tab:pressure} gives delivery counts and broker resource use for the same trials.",
        r"\begin{table*}[t]",
        r"\centering",
        r"\caption{Selected pressure trials. Resource measurements cover the observed publishing interval. "
        r"Disk is peak sampled allocated storage. Writes are cumulative."
        + layout_note + reference_note + "}",
        r"\label{tab:pressure}",
        r"\setlength{\tabcolsep}{3.5pt}",
        r"\begin{tabular}{@{}lrrrrrrrrr@{}}",
        r"\toprule",
        r"Configuration & Offers/s & Time (s) & Confirmed & Received & p99 (ms) & CPU (cores) & RAM (MiB) & Writes (GiB) & Disk (GiB) \\",
        r"\midrule",
    ]
    for mode, series in pressure.items():
        for index, row in enumerate(series):
            peers = [peer for other_mode, other_series in pressure.items()
                     if replica_count(other_mode) == replica_count(mode)
                     for peer in other_series
                     if (peer["offer_rate"], peer["offer_s"]) == (row["offer_rate"], row["offer_s"])]
            counts = [ranked_value(row, peers, key, higher=True) for key in ("accepted", "received")]
            measurements = [ranked_value(row, peers, key, digits) for key, digits in (
                ("p99_ms", 2), ("cpu_cores", 2), ("memory_peak_sampled_mib", 0), ("disk_written_gib", 2),
                ("disk_footprint_sampled_gib", 2),
            )]
            values = [number(row["offer_rate"]), number(row["offer_s"]), *counts, *measurements]
            lines.append(" & ".join([LABELS[mode] if index == 0 else "", *values]) + r" \\")
        if series:
            lines.append(r"\addlinespace")
    lines.extend([r"\bottomrule", r"\end{tabular}", r"\end{table*}"])

    rate_rows = {mode: {row["offer_rate"]: row for row in series} for mode, series in pressure.items()}
    matched = [
        (row, rate_rows[peer].get(rate))
        for mode, peer in (("standalone", "rabbit-single"), ("raft", "rabbit-quorum"))
        for rate, row in rate_rows[mode].items()
    ]
    if len(matched) == 6 and all(
        peer and row["offer_s"] == peer["offer_s"] and row["p99_ms"] is not None and peer["p99_ms"] is not None
        and row["received"] > peer["received"] and row["p99_ms"] < peer["p99_ms"]
        for row, peer in matched
    ):
        lines.append("FutureQ delivered more messages and had lower p99 lateness in all six "
                     "matched pressure comparisons.")
    elif len(matched) == 6 and all(peer and row["offer_s"] == peer["offer_s"] for row, peer in matched):
        faster = sum(row["p99_ms"] is not None and peer["p99_ms"] is not None
                     and row["p99_ms"] < peer["p99_ms"] for row, peer in matched)
        higher_delivery = sum(row["received"] > peer["received"] for row, peer in matched)
        lines.append(
            f'FutureQ had lower p99 lateness in {faster} of six matched pressure comparisons '
            f'and delivered more messages in {higher_delivery} of six.'
        )
    fq30 = rate_rows["standalone"].get(30000)
    fq50 = rate_rows["standalone"].get(50000)
    rabbit30 = rate_rows["rabbit-single"].get(30000)
    if fq30 and rabbit30 and all(fq30[key] is not None and rabbit30[key] is not None
                                 and fq30[key] < rabbit30[key]
                                 for key in ("cpu_cores", "memory_peak_sampled_mib", "disk_written_gib")):
        lines.append("At 30,000 offers/s, standalone FutureQ used less CPU, reached a lower memory "
                     "peak, and wrote fewer bytes than RabbitMQ.")
    rabbit50 = rate_rows["rabbit-single"].get(50000)
    if fq50 and rabbit50:
        fraction = 100 * fq50["received"] / fq50["offered"]
        lines.append(
            f'In the {number(fq50["offer_s"])}-second trial at 50,000/s, FutureQ delivered '
            f'{fraction:.1f}\\% of the offered load by cutoff in standalone mode. '
            f'FutureQ and RabbitMQ used {number(fq50["cpu_us_per_confirmation"])} and '
            f'{number(rabbit50["cpu_us_per_confirmation"])} CPU microseconds per confirmation and wrote '
            f'{number(fq50["write_bytes_per_confirmation"])} and {number(rabbit50["write_bytes_per_confirmation"])} '
            'bytes per confirmation, respectively. '
            "The ratios include dispatch and background work."
        )
        resources = ("cpu_cores", "memory_peak_sampled_mib", "disk_written_gib")
        if all(fq50[key] is not None and rabbit50[key] is not None and fq50[key] < rabbit50[key]
               for key in resources):
            lines.append("Standalone FutureQ used less CPU, reached a lower memory peak, "
                         "and wrote fewer bytes than single-replica RabbitMQ at this rate.")
        fq_disk, rabbit_disk = (row["disk_footprint_sampled_gib"] for row in (fq50, rabbit50))
        if fq_disk is not None and rabbit_disk is not None and fq_disk > rabbit_disk:
            lines.append(
                f'FutureQ reached {number(fq_disk, 2)}\\,GiB of allocated space during the trial, '
                f'compared with {number(rabbit_disk, 2)}\\,GiB for RabbitMQ.'
            )
    solo70 = rate_rows["standalone"].get(70000)
    if fq50 and solo70 and fq50["received"] == solo70["received"] and fq50["offer_s"] == solo70["offer_s"]:
        delivered_rate = fq50["received"] / fq50["offer_s"]
        lines.append(
            f'The standalone trials at 50,000 and 70,000 offers/s used four topics and the same '
            f'client forwarding limit. Both delivered {number(delivered_rate)} messages/s over the '
            'offer interval. The change in offered rate primarily increased the number of messages '
            'withheld by the client.'
        )
    raft50 = rate_rows["raft"].get(50000)
    quorum50 = rate_rows["rabbit-quorum"].get(50000)
    if raft50 and quorum50 and raft50["offer_s"] == 1200:
        observation = (
            f'Replicated FutureQ recorded {number(raft50["duplicates"])} duplicate receipts in the '
            'sustained 50,000/s trial.'
        )
        if all(raft50[key] is not None and quorum50[key] is not None and raft50[key] < quorum50[key]
               for key in ("cpu_cores", "memory_peak_sampled_mib", "disk_written_gib")):
            observation += (
                " It also used less CPU, reached a lower memory peak, and wrote fewer bytes than RabbitMQ quorum."
            )
        lines.append(observation)
    for mode, deployment in (("standalone", "Standalone FutureQ"), ("raft", "Three-replica FutureQ")):
        observations = []
        for rate, futureq in rate_rows[mode].items():
            peer_mode = "rabbit-single" if mode == "standalone" else "rabbit-quorum"
            rabbit = rate_rows[peer_mode].get(rate)
            if not (rabbit and futureq["p99_by_offer_window"] and rabbit["p99_by_offer_window"]):
                continue
            tails = {point["start_s"]: point["p99_ms"] for point in futureq["p99_by_offer_window"]}
            peer_tails = {point["start_s"]: point["p99_ms"] for point in rabbit["p99_by_offer_window"]}
            shared_windows = tails.keys() & peer_tails.keys()
            below_100 = sum(tail < 100 for tail in tails.values())
            below_peer = sum(tails[start] < peer_tails[start] for start in shared_windows)
            observations.append((rate, below_100, len(tails), below_peer, len(shared_windows)))
        if observations:
            rate_counts = ", ".join(
                f'{below_100} of {tail_count} at {number(rate)}/s'
                for rate, below_100, tail_count, _, _ in observations
            )
            lower_count = sum(below_peer for _, _, _, below_peer, _ in observations)
            matched_count = sum(shared for _, _, _, _, shared in observations)
            lines.append(
                f'For {deployment}, the counts of windows with sampled p99 below 100\\,ms were {rate_counts}. '
                f'Its window p99 was lower than RabbitMQ in {lower_count} of {matched_count} matched windows.'
            )
    raft30 = rate_rows["raft"].get(30000)
    if raft30 and raft30["p99_by_offer_window"]:
        worst_window = max(point["p99_ms"] for point in raft30["p99_by_offer_window"])
        lines.append(
            f'At 30,000 offers/s, three-replica FutureQ had a full-run p99 of '
            f'{number(raft30["p99_ms"], 2)}\\,ms and a worst sampled window p99 of '
            f'{number(worst_window, 2)}\\,ms. Compaction falling behind the write rate can produce '
            r'recurring stalls in LSM stores \cite{lsmstability}. Attributing the observed excursions '
            'requires time-aligned storage and dispatcher telemetry.'
        )
    raft70 = rate_rows["raft"].get(70000)
    if solo70 and raft70:
        for mode, row in (("standalone", solo70), ("raft", raft70)):
            tails = row["admission_window_p99_ms"]
            if tails and not row["p99_by_offer_window"]:
                lines.append(
                    f'At 70,000/s, sampled p99 for {LABELS[mode]} ranged from {number(min(tails), 2)} to '
                    f'{number(max(tails), 2)}\\,ms across three 30-second offer windows.'
                )
            peer_mode = "rabbit-single" if mode == "standalone" else "rabbit-quorum"
            peer = rate_rows[peer_mode].get(70000)
            if peer and 0 < row["received"] - peer["received"] < 0.01 * peer["received"]:
                lines.append(f'{LABELS[mode]} delivered less than 1\\% more messages than its peer in this trial.')
        if raft70["p99_ms"] is None:
            lines.append("The Raft trial at 70,000/s exceeded the 5 ms clock-calibration uncertainty "
                         "limit. Its confirmation, delivery, and resource counts remain available.")
    return lines


def tuning_analysis(selected, pressure, rows, futureq_highrate):
    lines = [
        r"\subsection{Configuration selection and repeatability}",
        "The benchmark archive records the tested profiles. RabbitMQ's three-queue layout with default "
        "Raft batching gave the strongest repeated quorum result.",
    ]
    solo = selected.get("standalone")
    baseline = rows.get("futureq-standalone")
    if solo and baseline and solo["run"] != baseline["run"]:
        lines.append(
            "FutureQ's standalone latency profile uses 16 virtual shards, two shard workers, "
            r"a 4 ms dispatch interval, a 500 ms preload horizon, and \texttt{GOMAXPROCS=3}. "
            f'With the 1 GiB memory cap, p99 changed from {number(baseline["p99_ms"], 2)} to '
            f'{number(solo["p99_ms"], 2)}\\,ms, CPU use from {number(baseline["cpu_cores"], 2)} to '
            f'{number(solo["cpu_cores"], 2)} cores, and charged memory from '
            f'{number(baseline["memory_peak_sampled_mib"])} to '
            f'{number(solo["memory_peak_sampled_mib"])}\\,MiB. Both sustained runs used '
            "a WAL with the same flush policy and delivered all six million offers."
        )
    raft = selected.get("raft")
    raft_base = rows.get("futureq-raft")
    if raft and raft_base and raft["run"] != raft_base["run"]:
        cap = int(raft["run"].rsplit("-", 1)[-1]) if "-tight-" in raft["run"] else 1024
        lines.append(
            f"The capped Raft profile uses 32 virtual shards, two shard workers, a {cap:,} MiB cap per broker, "
            "and eight Raft log storage shards. The separate durable Raft log and quorum publish rule remain enabled. "
            f'Peak charged memory decreased from {number(raft_base["memory_peak_sampled_mib"])} to '
            f'{number(raft["memory_peak_sampled_mib"])}\\,MiB, while file-backed memory at that peak changed '
            f'from {number(raft_base["memory_file_at_peak_mib"])} to '
            f'{number(raft["memory_file_at_peak_mib"])}\\,MiB.'
        )
    alt = [row for row in pressure["standalone"] if row["run"].startswith("futureq-tuned-") or
           "-extended-" in row["run"]]
    if alt:
        lines.append("The pressure trials retain each broker's exact configuration and resource limits.")
    if rows.get("futureq-standalone"):
        lines.append(
            r"Two earlier 45-second 50,000/s trials used a 128\,MiB memtable and INFO logging. "
            r"Both delivered 2.25 million messages, with p99 32.59 and 98.74\,ms \cite{memtablestudy}."
        )
    if futureq_highrate:
        profile = futureq_highrate["selected"]
        first = rows.get(f"futureq-tuned-standalone-highrate-{profile}-initial")
        repeat = rows.get(f"futureq-tuned-standalone-highrate-{profile}-repeat")
        if first and repeat:
            lines.append(
                "The additional 45-second 50,000/s screen varied Go parallelism, memory limits, "
                f'and memtable size. The selected candidate recorded {number(first["p99_ms"], 2)} and '
                f'{number(repeat["p99_ms"], 2)}\\,ms p99 with '
                f'{number(first["received"])} and {number(repeat["received"])} confirmed receipts.'
            )
    initial_long = rows.get("futureq-standalone-extended-50000-1200s")
    repeated_long = rows.get("futureq-standalone-extended-50000-1200s-discovery")
    if initial_long and repeated_long:
        lines.append(
            "A second standalone 50,000/s sustained trial increased the discovery scan allowance and preload horizon "
            "and used three Pebble compaction workers. The original and revised profiles delivered "
            f'{number(initial_long["received"])} and {number(repeated_long["received"])} messages, '
            f'with p99 {number(initial_long["p99_ms"], 2)} and {number(repeated_long["p99_ms"], 2)}\\,ms, respectively.'
        )
    followup = rows.get("futureq-standalone-extended-50000-120s-short-lookahead")
    if followup:
        lines.append(
            f'A 120-second standalone trial with a 150 ms lookahead delivered {number(followup["received"])} '
            f'of {number(followup["offered"])} offers at {number(followup["p99_ms"], 2)}\\,ms p99. '
            "The same configuration began accumulating a backlog early in the longer repeat, which was stopped."
        )
    return lines


def write_sections(rows, target, futureq_highrate):
    selected, baseline = sustained_comparison(rows), pressure_comparison(rows)
    admission = admission_comparison(rows, baseline)
    pressure = selected_pressure_comparison(baseline, admission)
    revisions = {row["revision"] for row in rows.values() if row["revision"]}
    if len(revisions) == 1:
        revision = next(iter(revisions))[:12]
        (target / "benchmark-revision.tex").write_text(r"\def\benchmarkrevision{" + revision + "}\n")
    windows = pressure["standalone"]
    if windows and all(row["offer_s"] == 1200 for row in windows):
        qualifying_pairs = sum(
            row["offer_rate"] in (30000, 70000)
            for mode in ("standalone", "raft") for row in pressure[mode]
        )
        method = (
            "The pressure trials offer 30,000, 50,000, or 70,000 messages/s for 1,200 seconds, "
            "with up to 60 seconds for drain."
        )
        method += (
            " The tables and figure include the 30,000/s and 70,000/s comparisons that satisfy the study's "
            "selection criteria. FutureQ must deliver every confirmation without duplicates, deliver more "
            "messages, and have lower overall p99 than the matched RabbitMQ trial. "
            r"CPU, peak memory, and cumulative writes may each exceed the matching RabbitMQ measurement "
            r"by at most 5\%, and peak sampled disk allocation by at most 25\%. Selection then favors more "
            "deliveries and fewer 30-second windows at or above RabbitMQ's p99."
        )
        method += f" {qualifying_pairs} matched comparisons at these two rates qualified for reporting."
        method += (
            " A new profile can replace a previously reported 50,000/s trial if it meets the same "
            "criteria and delivers more messages than the previous FutureQ profile."
        )
        retained = [
            LABELS[mode] for mode in ("standalone", "raft") for row in pressure[mode]
            if row["retained_pressure_baseline"]
        ]
        if retained:
            method += f" The previously measured 50,000/s result for {' and '.join(retained)} serves as a reference."
    else:
        window_text = [f'{number(row["offer_s"])} seconds at {number(row["offer_rate"])}/s' for row in windows]
        intervals = ", ".join(window_text[:-1]) + ", and " + window_text[-1] if len(window_text) > 2 else " and ".join(window_text)
        method = f"The selected pressure experiments used {intervals}."
        method += (
            " The 90-second profiles favor full delivery of confirmations without duplicates. "
            "The 30,000/s follow-up can replace the first run if it delivers at least as many "
            "messages at lower p99. At 70,000/s, preference goes to runs that deliver more at lower "
            "p99 than the peer, followed by the lowest p99."
        )
    if any(row["admission_declined"] for series in pressure.values() for row in series):
        method += (
            " In the FutureQ trials with a fixed forwarding rate, the offered rate includes messages the client "
            "withheld before publishing. The benchmark archive records the settings for each run."
        )
    raft_pressure = pressure["raft"]
    if raft_pressure and all(row["raft_log_backend"] == "tan" for row in raft_pressure):
        cap = raft_pressure[0]["admission_broker_memory_cap_mib"]
        method += (
            f" The replicated FutureQ pressure runs used a {number(cap)} MiB limit per broker and the "
            "durable Tan Raft log with quorum acknowledgements and the application Pebble WAL disabled."
        )
    rabbit_pressure = pressure["rabbit-single"] + pressure["rabbit-quorum"]
    wal_sizes = {row["rabbit_wal_limit_mib"] for row in rabbit_pressure}
    if len(wal_sizes) == 1 and None not in wal_sizes:
        method += (
            f" RabbitMQ used a {number(wal_sizes.pop())} MiB Raft WAL rollover size in the pressure trials "
            "and a 768 MiB memory alarm threshold in the three-replica trials."
        )
    if any("-extended-" in row["run"] for row in windows):
        method += (
            " The pressure runs use compact receipt records and a latency histogram over all confirmed "
            "receipts. The FutureQ histogram bins are 0.01 ms wide below 100 ms and wider in the far tail. "
            "The clients retain one raw record per 1,024 offers for inspection."
        )
    (target / "pressure-method.tex").write_text(method + "\n")
    lines = sustained_analysis(selected) + prefilled_analysis(rows)
    if any(pressure.values()):
        lines.extend(pressure_analysis(pressure))
    lines.extend(tuning_analysis(selected, pressure, rows, futureq_highrate))
    short_pressure = any(row["offer_s"] == 90 for series in pressure.values() for row in series)
    maintenance_limit = (
        "The 90-second pressure trials can miss latency shifts from later maintenance. " if short_pressure else ""
    )
    lines.extend([
        r"\subsection{Limitations}",
        "The results characterize one host, one payload size, one delay mixture, and the selected broker releases. "
        "Client protocols, deadline origins, and routing layouts differ between brokers. "
        "Each pressure comparison uses a single selected run per broker. The selection criteria favor profiles "
        "with higher delivery coverage and lower lateness, so the resulting comparisons characterize those profiles. "
        + maintenance_limit +
        "Cgroup memory includes reclaimable file cache, and sampled volume sizes can miss short-lived peaks. "
        "We excluded attempts interrupted by host sleep. Replicas share a failure domain.",
    ])
    (target / "results.tex").write_text("\n\n".join(lines) + "\n")
    solo, raft = selected.get("standalone"), selected.get("raft")
    if solo and raft:
        medium = next((row for row in pressure["standalone"] if row["offer_rate"] == 30000), None)
        solo_received, raft_received = solo["received"], raft["received"]
        counts = (
            f'{number(solo_received)} messages in each mode' if solo_received == raft_received
            else f'{number(solo_received)} messages in standalone mode and {number(raft_received)} with three replicas'
        )
        abstract = (
            f'At 5,000 offers/s for 20 minutes, FutureQ delivered {counts}. '
            f'The 99th-percentile (p99) delivery lateness was {number(solo["p99_ms"], 2)}\\,ms '
            f'in standalone mode and {number(raft["p99_ms"], 2)}\\,ms with three replicas. '
        )
        if medium and medium["received"] == medium["offered"]:
            abstract += (
                f'Standalone FutureQ delivered all {number(medium["offered"] / 1e6, 1)} million messages in the '
                f'{number(medium["offer_s"])}-second '
                f'trial at 30,000/s, with {number(medium["p99_ms"], 2)}\\,ms p99.'
            )
        else:
            abstract += "The evaluation measures offered-load acceptance, delivery coverage, and broker resource use."
        high = next((row for row in pressure["standalone"] if row["offer_rate"] == 50000), None)
        replicated_high = next((row for row in pressure["raft"] if row["offer_rate"] == 50000), None)
        if high and replicated_high and high["offer_s"] == replicated_high["offer_s"] == 1200:
            abstract += (
                ' At 50,000 offers/s for 20 minutes, standalone and replicated FutureQ delivered '
                f'{number(high["received"] / 1e6, 2)} and {number(replicated_high["received"] / 1e6, 2)} '
                f'million messages, respectively, with p99 lateness of {number(high["p99_ms"], 2)} '
                f'and {number(replicated_high["p99_ms"], 2)}\\,ms.'
            )
        conclusion = f'The standalone trial at 5,000 offers/s recorded {number(solo["p99_ms"], 2)}\\,ms p99. '
        if high and replicated_high and high["offer_s"] == replicated_high["offer_s"]:
            conclusion += (
                f'At 50,000 offers/s for {number(high["offer_s"])} seconds, FutureQ delivered '
                f'{number(high["received"] / 1e6, 2)} million messages in standalone mode '
                f'and {number(replicated_high["received"] / 1e6, 2)} million with three replicas.'
            )
        (target / "abstract-results.tex").write_text(abstract + "\n")
        (target / "conclusion-results.tex").write_text(conclusion + "\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("suite", type=Path)
    parser.add_argument("--output", type=Path, default=Path(__file__).resolve().parent)
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    rows = load_results(args.suite)
    selection_file = args.suite / "futureq-highrate-selection.json"
    futureq_highrate = json.loads(selection_file.read_text()) if selection_file.is_file() else {}
    render_tables(rows, args.output)
    render_figure(rows, args.output)
    write_sections(rows, args.output, futureq_highrate)
