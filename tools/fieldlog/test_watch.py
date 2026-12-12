"""Tests for watch.py over a synthetic field-data directory."""

import contextlib
import datetime as dt
import io
import json
import os
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import watch  # noqa: E402

T0 = dt.datetime(2026, 1, 1, 12, 0, tzinfo=dt.timezone.utc)
A, B = "02:00:00:00:00:01", "02:00:00:00:00:02"


class Args:
    stall_min, high, low, window_min = 15, 30, 10, 5


class WatchTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.state = os.path.join(self.dir, "state.json")
        self.rows = []

    def tearDown(self):
        shutil.rmtree(self.dir)

    def add(self, secs, ok=True, retry=0, bssid=A):
        self.rows.append({"ts": (T0 + dt.timedelta(seconds=secs)).isoformat(), "host": "pi",
                          "ssh_ok": ok, "bssid": bssid, "wireless": {"retry": retry}})

    def run_at(self, secs):
        day = os.path.join(self.dir, "pi", "2026-01-01")
        os.makedirs(day, exist_ok=True)
        with open(os.path.join(day, "snapshots.jsonl"), "w") as f:
            for r in self.rows:
                f.write(json.dumps(r) + "\n")
        return watch.run_once(self.dir, ["pi"], self.state, T0 + dt.timedelta(seconds=secs), Args)

    def test_quiet_then_high_then_low(self):
        for i in range(11):  # 10 drops/30 s = 20/min: MID
            self.add(i * 30, retry=i * 10)
        lines = self.run_at(300)
        self.assertEqual(len(lines), 1)
        self.assertIn("drop rate baseline 20/min (MID)", lines[0])
        self.assertTrue(lines[0].startswith((T0 + dt.timedelta(seconds=300)).astimezone().strftime("%Y-%m-%d ")))
        self.assertEqual(self.run_at(300), [])  # no change, no line
        for i in range(11, 22):  # 30 drops/30 s = 60/min
            self.add(i * 30, retry=100 + (i - 10) * 30)
        lines = self.run_at(630)
        self.assertEqual(len(lines), 1)
        self.assertIn("DROP RATE MID->HIGH", lines[0])
        for i in range(22, 33):  # flat
            self.add(i * 30, retry=430)
        self.assertIn("DROP RATE HIGH->LOW", self.run_at(960)[0])

    def test_roam_back_is_not_high(self):
        # On A at 3000, a minute on B (its own counter), back on A at 3002.
        for i, (b, v) in enumerate([(A, 3000), (A, 3000), (B, 0), (B, 1), (A, 3001), (A, 3002),
                                    (A, 3002), (A, 3003), (A, 3003), (A, 3004), (A, 3004)]):
            self.add(i * 30, retry=v, bssid=b)
        lines = self.run_at(300)
        self.assertIn("(LOW)", lines[0])

    def test_long_stall_and_its_end(self):
        self.add(0)
        for i in range(1, 40):
            self.add(i * 30, ok=False)
        lines = self.run_at(40 * 30)
        self.assertTrue(any("LONG STALL: no successful poll for 20 min" in l for l in lines), lines)
        self.assertFalse(any("LONG STALL" in l for l in self.run_at(41 * 30)))  # reported once
        self.add(42 * 30)
        self.assertTrue(any("LONG STALL ENDED" in l for l in self.run_at(42 * 30)))

    def test_short_stall_is_quiet(self):
        self.add(0)
        for i in range(1, 10):
            self.add(i * 30, ok=False)
        self.assertFalse(any("STALL" in l for l in self.run_at(300)))

    def test_bad_thresholds_are_a_usage_error(self):
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            watch.main(["--dir", self.dir, "--high", "5", "--low", "10", "pi"])
        self.assertEqual(cm.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
