#!/usr/bin/env python3
"""Compare Claude usage corpus output against baseline build 90acea872.

The cost score mirrors the extended corpus comparator. It is a stable relative
price vector used to find regressions across parser paths, not an account price.
"""

import argparse
import gzip
import json
from collections import Counter
from contextlib import contextmanager
from dataclasses import dataclass
from itertools import zip_longest
from pathlib import Path


PATHS = ("A", "B", "C", "T1", "T2", "D", "E")
TTL_FIELDS = ("ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens",
              "ephemeral_30m_input_tokens", "ephemeral_12h_input_tokens")
MISSING = object()


@contextmanager
def open_text(path: str):
    if path.endswith(".gz"):
        with gzip.open(path, "rt", encoding="utf-8") as stream:
            yield stream
    else:
        with Path(path).open("r", encoding="utf-8") as stream:
            yield stream


def parse_row(line: str) -> tuple[str, str, dict[str, tuple[int, ...]]]:
    fields = line.rstrip("\n").split("\t")
    width, remainder = divmod(len(fields) - 2, len(PATHS))
    # The archived baseline output predates the 30m and 12h columns.
    if remainder or width not in (7, 9):
        raise ValueError(f"invalid differential row width: {len(fields)}")

    usage = {}
    for offset in range(2, len(fields), width):
        name = fields[offset]
        if name not in PATHS:
            raise ValueError(f"unknown parser path {name!r}")
        tokens = tuple(int(value) for value in fields[offset + 1 : offset + width])
        usage[name] = tokens + (0, 0) if width == 7 else tokens
    if set(usage) != set(PATHS):
        raise ValueError(f"missing parser paths in row {fields[0]}")
    return fields[0], fields[1], usage


def creation_cost(tokens: tuple[int, ...]) -> int:
    creation, five_minute, one_hour = tokens[3:6]
    thirty_minute, twelve_hour = tokens[6:] or (0, 0)
    unclassified = max(creation - five_minute - one_hour - thirty_minute - twelve_hour, 0)
    # Corpus prices in twentieths of the ordinary input price. OpenAI writes
    # use the generic 1.25x short price and the catalog's 2.5x long price.
    return 25 * (five_minute + unclassified + thirty_minute) + 40 * one_hour + 50 * twelve_hour


def cost(tokens: tuple[int, ...]) -> int:
    return 20 * tokens[0] + 100 * tokens[1] + 2 * tokens[2] + creation_cost(tokens)


def count(value) -> int:
    return max(int(value or 0), 0)


@dataclass(frozen=True)
class FrameEvidence:
    prompt: int
    miss: int | None
    creation_limit: int
    max_read: int
    last_read: int
    explicit_input: int

    @classmethod
    def from_frames(cls, frames):
        prompt = cap = max_read = last_read = 0
        miss = None
        has_complete_frame = False
        bucket_maxima = [0] * len(TTL_FIELDS)
        pending_inputs = set()
        explicit_input = 0
        for frame in frames:
            total = count(frame.get("prompt_tokens"))
            prompt = max(prompt, total)
            details = frame.get("cache_creation") or {}
            buckets = [count(details.get(key)) for key in TTL_FIELDS]
            for name in ("input_tokens_details", "prompt_tokens_details"):
                aliases = (frame.get(name) or {}).get("cache_write_tokens_details")
                if aliases:
                    buckets[2] = max(buckets[2], count(aliases.get("ttl_30m_tokens")))
                    buckets[3] = max(buckets[3], count(aliases.get("ttl_12h_tokens")))
            for index, observed in enumerate(buckets):
                bucket_maxima[index] = max(bucket_maxima[index], observed)
            detail_total = sum(buckets)
            has_complete_frame |= (frame.get("cache_creation_input_tokens") is not None or
                                   all(details.get(key) is not None for key in TTL_FIELDS[:2]))
            cap = max(cap, count(frame.get("cache_creation_input_tokens")), detail_total)
            for value in (frame.get("cache_read_input_tokens"), frame.get("cached_tokens"),
                          (frame.get("prompt_tokens_details") or {}).get("cached_tokens"),
                          frame.get("prompt_cache_hit_tokens")):
                if count(value):
                    last_read = count(value)
                    max_read = max(max_read, last_read)
                    break
            native = count(frame.get("input_tokens"))
            if total:
                pending_inputs.discard(total)
                explicit_input = max(explicit_input, max(pending_inputs, default=0))
                pending_inputs.clear()
            if total and native != total:
                explicit_input = max(explicit_input, native)
            if frame.get("prompt_cache_miss_tokens") is not None:
                miss = max(miss or 0, count(frame["prompt_cache_miss_tokens"]))
            elif not total:
                if miss is None and not prompt:
                    pending_inputs.add(native)
                elif native != prompt:
                    explicit_input = max(explicit_input, native)
        # Sparse reports accumulate across frames. Their independent maxima
        # bound the evidence even though no single-frame cap applies.
        limit = cap if has_complete_frame else sum(bucket_maxima)
        return cls(prompt, miss, limit, max_read, last_read, explicit_input)

    def input_floor(self, cache_read, cache_creation):
        return max(self.prompt - cache_read - cache_creation, self.miss or 0, self.explicit_input)


def new_duplicate_input(before, after, evidence):
    added = after[0] - before[0]
    billed_cache = after[2] + after[3]
    floor = evidence.input_floor(after[2], after[3])
    if added <= 0 or after[0] <= floor or after[2] < before[2] or after[3] < before[3]:
        return False
    if before[0] <= floor < after[0] <= evidence.prompt:
        return after[0] - floor <= billed_cache
    return evidence.miss is not None and before[0] == evidence.miss and added <= billed_cache


def has_new_duplicate_input(baseline, candidate, frames):
    evidence = FrameEvidence.from_frames(json.loads(frame) for frame in frames.split(" || "))
    return new_duplicate_input(baseline, candidate, evidence)


def has_cache_bucket_regression(before, after):
    return 2 * after[2] + creation_cost(after) < 2 * before[2] + creation_cost(before)


def capped_reference(tokens, cap):
    # Charge the most expensive retained baseline details first. Only remove
    # the portion the upstream frame evidence proves was counted twice.
    remaining = cap
    allocation = [0, 0, 0, 0]
    for index in (3, 1, 2, 0):
        observed = tokens[4 + index] if len(tokens) > 4 + index else 0
        allocation[index] = min(observed, remaining)
        remaining -= allocation[index]
    allocation[0] += remaining
    return (*tokens[:3], cap, *allocation)


def compare_path(before, after, evidence, counts):
    difference = cost(after) - cost(before)
    counts["cost_lower" if difference < 0 else "cost_higher" if difference > 0 else "cost_equal"] += 1

    # Some baseline snapshots already sum mutually exclusive TTL buckets.
    # Compare cache cost after removing only the excess proved by the frames.
    cap = evidence.creation_limit
    reference = before
    if before[3] > cap:
        counts["baseline_overcount"] += 1
        reference = capped_reference(before, cap)
    overcount = after[3] > cap or sum(after[4:]) > after[3]
    if overcount:
        counts["new_overcount"] += 1

    regression = has_cache_bucket_regression(reference, after)
    if regression:
        counts["cache_bucket_regressions"] += 1
    before_total = before[0] + before[2] + before[3]
    after_total = after[0] + after[2] + after[3]
    deduction = before[0] - after[0]
    accounted = (evidence.prompt > 0 or evidence.miss is not None) and (
        0 < deduction <= after[2] + after[3] and after_total >= evidence.prompt
        and after[0] >= evidence.input_floor(after[2], after[3])
    )
    if deduction > 0 and not accounted:
        counts["input_invariant_violations"] += 1
    if difference < 0:
        preserved = after[1] >= before[1] and not regression
        if reference != before and not overcount and preserved and (deduction <= 0 or accounted):
            counts["baseline_overcount_fixed"] += 1
        elif accounted and preserved:
            counts["explained_input_reduction"] += 1
        else:
            counts["unexplained"] += 1

    if before_total < evidence.prompt:
        counts["baseline_prompt_shortfall"] += 1
    if after_total < evidence.prompt:
        if after_total < before_total:
            counts["prompt_invariant_violations"] += 1
        else:
            counts["inherited_prompt_shortfall"] += 1
    if new_duplicate_input(before, after, evidence):
        counts["a_duplicate"] += 1

    if (evidence.prompt <= 0 or evidence.last_read >= evidence.max_read or deduction <= 0
            or before[2] != evidence.last_read or after[2] != evidence.max_read
            or before[0] != evidence.input_floor(before[2], before[3])
            or after[0] != evidence.input_floor(after[2], after[3])):
        return False
    # Hold the candidate creation allocation and independent inputs fixed.
    # This isolates the read effect even when creation also changed on the row.
    input_at_baseline_read = evidence.input_floor(before[2], after[3])
    read_deduction = input_at_baseline_read - after[0]
    if read_deduction <= 0:
        return False
    counts["cache_read_repartition"] += 1
    counts["cache_read_repartition_with_creation_change"] += before[3] != after[3]
    counts["cache_read_repartition_cost_delta"] += 2 * (after[2] - before[2]) - 20 * read_deduction
    counts["cache_read_repartition_row_cost_delta"] += difference
    return True


def compare_distribution(label: str, baseline_path: str, candidate_path: str, expected_rows: int) -> bool:
    stats = {path: Counter() for path in PATHS}
    row_count = repartition_rows = 0
    with open_text(baseline_path) as baseline_stream, open_text(candidate_path) as candidate_stream:
        for baseline_line, candidate_line in zip_longest(baseline_stream, candidate_stream, fillvalue=MISSING):
            if baseline_line is MISSING or candidate_line is MISSING:
                raise ValueError(f"{label}: baseline and candidate row counts differ")
            baseline_id, baseline_frames, baseline_usage = parse_row(baseline_line)
            candidate_id, candidate_frames, candidate_usage = parse_row(candidate_line)
            if baseline_id != candidate_id or baseline_frames != candidate_frames:
                raise ValueError(f"{label}: generated inputs differ at row {row_count}")
            row_count += 1

            frames = [json.loads(frame) for frame in candidate_frames.split(" || ")]
            stream = FrameEvidence.from_frames(frames)
            body = FrameEvidence.from_frames(frames[-1:]) if len(frames) > 1 else stream
            repartition = False
            for path in PATHS:
                evidence = body if path in ("D", "E") else stream
                repartition |= compare_path(baseline_usage[path], candidate_usage[path], evidence, stats[path])
            repartition_rows += repartition

    print(f"{label}: rows={row_count} distinct_cache_read_repartition={repartition_rows}")
    if row_count != expected_rows:
        print(f"  expected_rows={expected_rows}")
    failures = ("unexplained", "a_duplicate", "new_overcount", "input_invariant_violations",
                "prompt_invariant_violations", "cache_bucket_regressions")
    columns = ("cost_lower", "explained_input_reduction", "baseline_overcount_fixed", "cost_higher", "cost_equal",
               *failures, "baseline_overcount", "baseline_prompt_shortfall", "inherited_prompt_shortfall",
               "cache_read_repartition", "cache_read_repartition_with_creation_change",
               "cache_read_repartition_cost_delta", "cache_read_repartition_row_cost_delta")
    for path, counts in stats.items():
        print(f"  {path}: " + " ".join(f"{key}={counts[key]}" for key in columns))
    return row_count == expected_rows and not any(counts[key] for counts in stats.values() for key in failures)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--original", nargs=2, metavar=("BASELINE", "CANDIDATE"), required=True)
    parser.add_argument("--wide", nargs=2, metavar=("BASELINE", "CANDIDATE"), required=True)
    args = parser.parse_args()

    results = (
        compare_distribution("original", *args.original, expected_rows=400006),
        compare_distribution("wide", *args.wide, expected_rows=600000),
    )
    return 0 if all(results) else 1


if __name__ == "__main__":
    raise SystemExit(main())
