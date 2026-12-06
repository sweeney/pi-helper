"""Tests for summarize.summarize_host over a synthetic field-data directory."""

import datetime as dt
import contextlib
import io
import json
import os
import re
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import fieldlog  # noqa: E402
import summarize  # noqa: E402

STRANDED = os.path.join(HERE, "..", "..", "internal", "daemon", "testdata", "stranded-after-failed-recovery.jsonl")
T0 = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)
SINCE = "2025-12-31T00:00:00+00:00"


def ts(secs):
    return (T0 + dt.timedelta(seconds=secs)).isoformat()


class SummarizeTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.day = os.path.join(self.dir, "pi", "2026-01-01")
        os.makedirs(self.day)

    def tearDown(self):
        shutil.rmtree(self.dir)

    def write(self, kind, rows):
        with open(os.path.join(self.day, kind + ".jsonl"), "w") as f:
            for r in rows:
                f.write(json.dumps(r) + "\n")

    def snaps(self, retries=(0, 0), step_min=5):
        self.write("snapshots", [{"ts": ts(i * step_min * 60), "ssh_ok": True, "wireless": {"retry": r, "level_dbm": -60}}
                                 for i, r in enumerate(retries)])

    def summary(self):
        return summarize.summarize_host(self.dir, "pi", SINCE)

    @staticmethod
    def spans(lines):
        return [int(m.group(1)) for l in lines if (m := re.search(r"wifi down .*\((\d+)s\)$", l))]

    @unittest.skipUnless(os.path.exists(STRANDED), "needs the recovery replay fixture")
    def test_wifi_down_with_tailscale_up(self):
        # The real stranding: Tailscale keeps the overall status connected, so
        # pi-helper logs only "wifi: connected → disconnected", never "status:".
        with open(STRANDED) as f:
            rows = [json.loads(l) for l in f]
        self.assertFalse(any("status:" in r["msg"] for r in rows))
        entries = [{"MESSAGE": r["msg"], "SYSLOG_IDENTIFIER": r["src"],
                    "__REALTIME_TIMESTAMP": str(int((T0.timestamp() + r["t"]) * 1e6))} for r in rows]
        self.write("events", [ev for ev, _ in fieldlog.extract_events(entries)])
        self.snaps()
        out = self.summary()
        self.assertEqual(self.spans(out), [76, 72, 0, 75, 9, 3])
        self.assertTrue(any("wifi down since" in l and "not back" in l for l in out), out)

    def test_status_line_carrying_wifi(self):
        msgs = [
            (0, "network: state changed: status: connected → disconnected, wifi: connected → disconnected"),
            (30, "network: state changed: status: disconnected → connected, wifi: disconnected → connected"),
            (40, "network: state changed: wifi: connected → disconnected, ip: 192.0.2.1 → 100.64.0.1"),
            # The overall status changes on its own (another link): wifi stays down.
            (45, "network: state changed: status: disconnected → connected, ip: 192.0.2.1 → 100.64.0.1"),
            (50, "network: state changed: wifi: disconnected → connected, ip: 100.64.0.1 → 192.0.2.1"),
        ]
        entries = [{"MESSAGE": m, "SYSLOG_IDENTIFIER": "pi-helper",
                    "__REALTIME_TIMESTAMP": str(int((T0.timestamp() + t) * 1e6))} for t, m in msgs]
        evs = [ev for ev, _ in fieldlog.extract_events(entries)]
        self.assertEqual([e["kind"] for e in evs], ["pihelper_status", "pihelper_status", "pihelper_wifi_state",
                                                    "pihelper_status", "pihelper_wifi_state"])
        self.write("events", evs)
        self.snaps()
        out = self.summary()
        self.assertEqual(self.spans(out), [30, 10])
        self.assertFalse(any("not back" in l for l in out))

    def test_events_from_before_wifi_new_was_recorded(self):
        msg = "network: state changed: status: connected → disconnected, wifi: connected → disconnected"
        self.write("events", [
            {"ts": ts(0), "kind": "pihelper_status", "old": "connected", "new": "disconnected", "message": msg},
            {"ts": ts(20), "kind": "pihelper_status", "old": "disconnected", "new": "connected",
             "message": "network: state changed: status: disconnected → connected"},  # not wifi
            {"ts": ts(25), "kind": "pihelper_status", "old": "disconnected", "new": "connected"},  # no message at all
        ])
        self.snaps()
        self.assertEqual(self.spans(self.summary()), [25])

    def test_no_wifi_transitions(self):
        self.write("events", [])
        self.snaps()
        out = self.summary()
        self.assertEqual(self.spans(out), [])
        self.assertIn("- disconnects: none", out)

    def test_retry_drops_count_after_counter_reset(self):
        # +50, then a reset to 20 (20 since the reset), then +10: 80 over 15 min.
        self.write("events", [])
        self.snaps(retries=(100, 150, 20, 30))
        out = self.summary()
        self.assertIn("- radio retry-drops 5/min (80 over 15 min)", out)


class FollowUpSummarizeTests(unittest.TestCase):
    def test_no_hardware_does_not_end_a_down_span(self):
        def ev(ts, old, new):
            return {"ts": ts, "kind": "pihelper_wifi_state", "old": old, "new": new}
        spans, down = summarize.wifi_down_spans([
            ev("t1", "connected", "disconnected"),
            ev("t2", "disconnected", "no-hardware"),
            ev("t3", "no-hardware", "connected"),
        ])
        self.assertEqual(spans, [("t1", "t3")])
        self.assertIsNone(down)

    def test_missing_dir_is_a_usage_error(self):
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            summarize.main(["--dir", "/nonexistent/fl"])
        self.assertEqual(cm.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
