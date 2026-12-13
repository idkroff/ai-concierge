"""Measure PRD §3.3 on exported event JSONL. Standard library only."""
import argparse
import csv
import json
import math
from collections import Counter, defaultdict
from datetime import datetime
from pathlib import Path
from statistics import median

FOLLOWUP = {"repeat", "reschedule", "cancel"}
CHANGES = {"reschedule", "cancel"}
PREFERENCE_CATEGORIES = {"hall", "table", "menu"}


def parse_time(value):
    dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if dt.tzinfo is None:
        raise ValueError("timestamps must have a timezone")
    return dt


def load(path):
    events = []
    with Path(path).open(encoding="utf-8") as src:
        for i, line in enumerate(src, 1):
            if not line.strip():
                continue
            e = json.loads(line)
            if not all(e.get(key) for key in ("event_id", "event_type", "user_key", "ts")):
                raise ValueError(f"missing required event fields at line {i}")
            e["ts"] = parse_time(e["ts"])
            attrs = e.get("attrs")
            if isinstance(attrs, str):
                attrs = json.loads(attrs)
            e["attrs"] = attrs or {}
            events.append(e)
    if len({r["event_id"] for r in events}) != len(events):
        raise ValueError("duplicate event_id in input")
    return sorted(events, key=lambda e: (e["ts"], e["event_id"]))


def ratio(num, den):
    return {"numerator": num, "denominator": den, "fraction": num / den if den else None}


def p95(values):
    return sorted(values)[math.ceil(len(values) * 0.95) - 1] if values else None


def manual_labels(path):
    if not path:
        return {}
    labels = {}
    with Path(path).open(encoding="utf-8") as src:
        for row in csv.DictReader(src):
            key = row["task_id"]
            if not key or key in labels or row["wrong_action"] not in ("0", "1"):
                raise ValueError("invalid or duplicate task label")
            labels[key] = int(row["wrong_action"])
    return labels


def pilot(path):
    """Eight counterbalanced, complete, paired participants only."""
    participants = defaultdict(dict)
    orders = {}
    with Path(path).open(encoding="utf-8") as src:
        for row in csv.DictReader(src):
            person = row["participant"]
            first = row["first"]
            key = row["variant"], row["task_type"]
            if not person or first not in {"on", "off"} or orders.setdefault(person, first) != first:
                raise ValueError("invalid participant/order")
            if key in participants[person]:
                raise ValueError("duplicate paired pilot task")
            seconds = (parse_time(row["confirmed"]) - parse_time(row["started"])).total_seconds()
            if seconds < 0:
                raise ValueError("confirmation precedes start")
            participants[person][key] = seconds
    if Counter(orders.values()) != {"on": 4, "off": 4}:
        raise ValueError("pilot requires 8 participants with counterbalanced order")
    required = {(variant, kind) for variant in ["on", "off"] for kind in FOLLOWUP}
    if any(set(data) != required for data in participants.values()):
        raise ValueError("missing or unexpected pilot task")
    times = {v: median(row[v, k] for row in participants.values() for k in FOLLOWUP)
             for v in ("on", "off")}
    return {"participants": 8, "tasks_per_variant": 24, "median_seconds": times,
            "reduction": 1 - times["on"] / times["off"] if times["off"] else None}


def calculate(events, labels=None):
    labels = labels or {}
    active, cleared = set(), set()
    groups = defaultdict(list)
    latencies = defaultdict(list)
    messages = memory = attempts = embeddings = unlinked = 0
    key_uses = Counter()
    types = Counter()
    for e in events:
        event, user, attrs = e["event_type"], e["user_key"], e["attrs"]
        types[event] += 1
        if e.get("task_id"):
            groups[user, e["task_id"]].append(e)
        if event == "task_confirmed":
            active.add(user)
        if event == "memory_cleared":
            cleared.add(user)
        if event == "message_received":
            messages += 1
        if event == "response_latency_ms":
            if attrs.get("kind") not in {"confirmation_screen", "other"} or attrs["ms"] < 0:
                raise ValueError("invalid latency sample")
            latencies[attrs["kind"]].append(attrs["ms"])
        if event == "llm_call" and attrs.get("purpose") == "memory":
            if attrs.get("kind") == "embedding":
                embeddings += 1
            elif attrs.get("kind") == "completion":
                memory += 1
                attempts += attrs.get("attempts", 1)
                keys = attrs.get("message_keys", [])
                if not keys or len(keys) != attrs.get("messages", len(keys)):
                    unlinked += 1
                key_uses.update(keys)

    durations, texts = [], []
    eligible = applied = unmatched = missing_starts = inconsistent_counts = 0
    changes = set()
    consumed = set()
    for (user, task), rows in groups.items():
        by_type = defaultdict(list)
        for row in rows:
            by_type[row["event_type"]].append(row)
        confirmed = by_type["task_confirmed"]
        for call in by_type["call_started"]:
            prior = next((e for e in confirmed if e["ts"] < call["ts"]
                          and e["event_id"] not in consumed), None)
            if prior:
                consumed.add(prior["event_id"])
            else:
                unmatched += 1
        if not confirmed:
            continue
        conf = confirmed[0]
        kind = conf.get("task_type")
        if kind in CHANGES:
            changes.add(task)
        if kind in FOLLOWUP:
            start = next((e for e in by_type["task_started"] if e["ts"] <= conf["ts"]), None)
            if start is None:
                missing_starts += 1
            else:
                durations.append((conf["ts"] - start["ts"]).total_seconds())
                # The initial message precedes task_started by a microsecond.
                count = sum(e["ts"] <= conf["ts"] for e in by_type["message_received"])
                if conf["attrs"].get("messages_in_task", count) != count:
                    inconsistent_counts += 1
                texts.append(count)
        if kind in {"repeat", "new_booking"}:
            def pref_ids(event):
                return {e["attrs"]["pref_id"] for e in by_type[event]
                        if e["attrs"].get("category") in PREFERENCE_CATEGORIES}
            kept, excluded = pref_ids("preference_applied"), pref_ids("preference_excluded")
            if conf["attrs"].get("eligible_preferences") or kept or excluded:
                eligible += 1
                applied += bool(kept - excluded)

    unmatched += sum(e["event_type"] == "call_started" and not e.get("task_id") for e in events)
    if labels.keys() - changes:
        raise ValueError("reviewed task outside confirmed reschedules and cancellations")
    results = [e for e in events if e["event_type"] == "call_result" and e.get("task_type") != "other"]
    if any(not isinstance(e["attrs"].get("agreed"), bool) for e in results):
        raise ValueError("missing explicit agreement flag")
    confirmation = latencies["confirmation_screen"]
    other = latencies["other"]
    return {
        "event_counts": dict(sorted(types.items())),
        "M-1": {"tasks": len(durations), "median_seconds": median(durations) if durations else None,
                "missing_start": missing_starts},
        "P-1": {**ratio(sum(n <= 2 for n in texts), len(texts)),
                "message_count_disagreements": inconsistent_counts},
        "P-2": ratio(applied, eligible),
        "G-1": {"calls": types["call_started"], "without_prior_confirmation": unmatched,
                "changes": len(changes), "manually_reviewed": len(labels),
                "wrong_action_fraction": sum(labels.values()) / len(changes)
                if changes and len(labels) == len(changes) else None},
        "G-2": ratio(len(cleared & active), len(active)),
        "G-3": ratio(sum(e["attrs"]["agreed"] for e in results), len(results)),
        "G-4": {"confirmation_p95_ms": p95(confirmation), "confirmation_samples": len(confirmation),
                "other_p95_ms": p95(other), "other_samples": len(other),
                "memory_per_message": ratio(memory, messages), "memory_attempts": attempts,
                "embeddings": embeddings, "unlinked_batches": unlinked,
                "linked_inputs": len(key_uses),
                "max_calls_per_linked_input": max(key_uses.values(), default=None)}
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("events", type=Path)
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--labels", type=Path)
    parser.add_argument("--pilot", type=Path)
    args = parser.parse_args()
    report = calculate(load(args.events), manual_labels(args.labels))
    if args.baseline:
        before = calculate(load(args.baseline))
        new, old = report["G-4"]["other_p95_ms"], before["G-4"]["other_p95_ms"]
        report["G-4"]["other_delta_ms"] = new - old if None not in (new, old) else None
        report["baseline"] = before
    if args.pilot:
        report["M-1"]["paired_pilot"] = pilot(args.pilot)
    print(json.dumps(report, ensure_ascii=False, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()
