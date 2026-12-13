"""Small deterministic tests. No production data and no external dependencies."""
import csv
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from measure import calculate, p95, pilot


class MetricsTest(unittest.TestCase):
    def setUp(self):
        self.events = []

    def event(self, event_type, task="a", user="u", kind="repeat", **attrs):
        i = len(self.events)
        self.events.append(dict(event_id=str(i), ts=datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=i),
                                event_type=event_type, user_key=user, task_id=task, task_type=kind, attrs=attrs))

    def test_denominators(self):
        self.event("message_received")
        self.event("task_started")
        self.event("preference_excluded", category="menu", pref_id="p")
        self.event("task_confirmed", messages_in_task=1, eligible_preferences=True)
        self.event("preference_applied", category="hall", pref_id="q")
        self.event("call_started")
        self.event("call_result", agreed=True)
        self.event("memory_cleared")
        self.event("memory_cleared", user="inactive")
        for event in ("message_received", "task_started", "message_received", "message_received"):
            self.event(event, task="b", user="v", kind="cancel")
        self.event("task_confirmed", task="b", user="v", kind="cancel", messages_in_task=3)
        self.event("call_started", task="b", user="v", kind="cancel")
        self.event("call_result", task="b", user="v", kind="cancel", agreed=False)
        self.event("task_confirmed", task="c", user="v", kind="new_booking", eligible_preferences=False)
        self.event("preference_excluded", task="d", user="v", kind="new_booking", category="menu", pref_id="r")
        self.event("task_confirmed", task="d", user="v", kind="new_booking", eligible_preferences=True)
        self.event("llm_call", purpose="memory", **{"kind_attr": "ignored"})
        self.events[-1]["attrs"].update(kind="completion", attempts=2, message_keys=["k1", "k2"], messages=2)
        report = calculate(self.events, {"b": 1})
        self.assertEqual(report["M-1"]["median_seconds"], 2.5)
        for key in ["P-1", "P-2", "G-2", "G-3"]:
            self.assertEqual(report[key]["fraction"], .5)
        self.assertEqual(report["G-1"]["without_prior_confirmation"], 0)
        self.assertEqual(report["G-1"]["wrong_action_fraction"], 1)
        self.assertEqual(report["G-4"]["memory_attempts"], 2)
        self.assertEqual(report["G-4"]["memory_per_message"]["fraction"], .25)
        self.assertEqual(report["G-4"]["max_calls_per_linked_input"], 1)

    def test_cross_user_and_second_call(self):
        self.event("task_confirmed")
        self.event("call_started", user="someone_else")
        self.event("call_started")
        self.event("call_started")
        self.assertEqual(calculate(self.events)["G-1"]["without_prior_confirmation"], 2)

    def test_unknowns_and_quantile(self):
        empty = calculate([])
        self.assertIsNone(empty["G-1"]["wrong_action_fraction"])
        self.assertIsNone(empty["G-2"]["fraction"])
        self.assertIsNone(empty["M-1"]["median_seconds"])
        self.assertEqual(p95(range(1, 101)), 95)
        self.assertIsNone(p95([]))

    def test_paired(self):
        with TemporaryDirectory() as d:
            p = Path(d) / "pilot.csv"
            with p.open("w", newline="") as out:
                rows = csv.writer(out)
                rows.writerow("participant first variant task_type started confirmed".split())
                for i in range(8):
                    for mode in ["on", "off"]:
                        for task in ["reschedule", "cancel", "repeat"]:
                            rows.writerow([i, "on" if i < 4 else "off", mode, task,
                                           "2026-01-01T10:00:00Z",
                                           f"2026-01-01T10:00:{10 if mode == 'on' else 20}Z"])
            self.assertEqual(pilot(p)["reduction"], .5)


if __name__ == "__main__":
    unittest.main()
