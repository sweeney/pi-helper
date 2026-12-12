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


class CounterTests(unittest.TestCase):
    A, B = "02:00:00:00:00:01", "02:00:00:00:00:02"

    def test_roam_away_and_back_is_not_a_jump(self):
        # The radio keeps a counter per AP: on A it reads 3000, on B it starts
        # from 0, and back on A it carries on from 3000. Seen as one series
        # that would be a fall and then a jump of ~3000.
        pts = [("t0", self.A, 3000), ("t1", self.A, 3010), ("t2", self.B, 0), ("t3", self.B, 4),
               ("t4", self.A, 3015), ("t5", self.A, 3020)]
        self.assertEqual(summarize.counter_deltas(pts),
                         [("t1", self.A, 10), ("t3", self.B, 4), ("t4", self.A, 5), ("t5", self.A, 5)])

    def test_reset_on_same_ap_counts_since_reset(self):
        pts = [("t0", self.A, 500), ("t1", self.A, 3), ("t2", self.A, 7)]
        self.assertEqual(summarize.counter_deltas(pts), [("t1", self.A, 3), ("t2", self.A, 4)])

    def test_missing_values_are_skipped(self):
        pts = [("t0", self.A, 1), ("t1", self.A, None), ("t2", self.A, 5)]
        self.assertEqual(summarize.counter_deltas(pts), [("t2", self.A, 4)])

    def test_by_ap_rows(self):
        def snap(secs, bssid, failed, packets):
            return {"ts": ts(secs), "bssid": bssid, "station": {"tx_failed": failed, "tx_packets": packets}}
        snaps = [snap(0, self.A, 100, 1000), snap(300, self.A, 150, 1100),      # A: 50/100
                 snap(600, self.B, 0, 10), snap(660, self.B, 2, 60),            # B: baseline, then 2/50
                 snap(720, self.A, 160, 1200), snap(900, self.A, 170, 1300)]    # back on A: 10/100, 10/100
        rows = summarize.by_ap_rows(snaps, 10, {self.A: "Hall"})
        self.assertEqual([(k, f, n) for k, f, n, _ in rows], [(rows[0][0], 50, 100), (rows[1][0], 22, 250)])
        self.assertEqual(rows[0][3], ["Hall"])
        self.assertCountEqual(rows[1][3], ["Hall", "00:02"])  # two polls each

    def test_retry_drops_ignore_a_roam_back(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        day = os.path.join(d, "pi", "2026-01-01")
        os.makedirs(day)
        rows = [(0, self.A, 1000), (120, self.A, 1010), (240, self.B, 1), (360, self.A, 1012), (480, self.A, 1020)]
        with open(os.path.join(day, "snapshots.jsonl"), "w") as f:
            for secs, b, v in rows:
                f.write(json.dumps({"ts": ts(secs), "ssh_ok": True, "bssid": b,
                                    "wireless": {"retry": v, "level_dbm": -60}}) + "\n")
        out = summarize.summarize_host(d, "pi", SINCE)
        self.assertIn("- radio retry-drops 2/min (20 over 8 min)", out)  # not ~1000 from the jump back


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

    def test_bucket_must_divide_an_hour(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            summarize.main(["--dir", d, "--by-ap", "--bucket", "7"])
        self.assertEqual(cm.exception.code, 2)

    def test_missing_dir_is_a_usage_error(self):
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            summarize.main(["--dir", "/nonexistent/fl"])
        self.assertEqual(cm.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
