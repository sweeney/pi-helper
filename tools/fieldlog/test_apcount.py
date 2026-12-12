"""Tests for apcount.count, using the scrubbed uplink-loss fixture."""

import contextlib
import io
import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import apcount  # noqa: E402

FIXTURE = os.path.join(HERE, "..", "..", "testdata", "field", "uplink-loss-msg4-roam-back.jsonl")


class CountTests(unittest.TestCase):
    def test_uplink_loss_fixture(self):
        with open(FIXTURE) as f:
            msgs = [json.loads(l)["msg"] for l in f]
        per_ap, host = apcount.count(msgs)
        lost = per_ap["02:00:00:00:00:01"]
        self.assertEqual(lost["assoc"], 1)
        self.assertEqual(lost["conn"], 1)
        self.assertEqual(lost["r15"], 1)
        self.assertEqual(lost["m3rtx"], 3)  # msg 3 re-sent three times
        back = per_ap["02:00:00:00:00:02"]
        self.assertEqual((back["assoc"], back["conn"], back["r15"], back["m3rtx"]), (1, 1, 0, 0))
        self.assertEqual(host["wrongkey"], 0)

    def test_stranding_markers(self):
        msgs = [
            "wlan0: Trying to associate with 02:00:00:00:00:01 (SSID='x' freq=2462 MHz)",
            "wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:01 reason=15",
            'wlan0: CTRL-EVENT-SSID-TEMP-DISABLED id=0 ssid="x" auth_failures=1 duration=10 reason=WRONG_KEY',
            "<info>  [1.0] device (wlan0): state change: need-auth -> failed (reason 'no-secrets', managed-type: 'full')",
            "wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:02 reason=34",
            "wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:02 reason=6",
        ]
        per_ap, host = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["r15"], 1)
        self.assertEqual(per_ap["02:00:00:00:00:02"]["r34"], 1)
        self.assertEqual(per_ap["02:00:00:00:00:02"]["other"], 1)
        self.assertEqual((host["wrongkey"], host["nosecret"]), (1, 1))

    def test_single_key_negotiation_is_not_a_retransmit(self):
        msgs = ["wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]",
                "wlan0: Trying to associate with 02:00:00:00:00:01 (SSID='x' freq=1)",
                "wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]"]
        per_ap, _ = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 0)


    def test_repeats_before_a_disconnect_count(self):
        neg = "wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]"
        msgs = ["wlan0: Trying to associate with 02:00:00:00:00:01 (SSID='x' freq=1)", neg,
                "wlan0: CTRL-EVENT-CONNECTED - Connection to 02:00:00:00:00:01 completed [id=0 id_str=]",
                neg, neg, "wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:01 reason=15"]
        per_ap, _ = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 2)

    def test_rekeys_on_a_link_that_stays_up_do_not_count(self):
        neg = "wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]"
        msgs = ["wlan0: Trying to associate with 02:00:00:00:00:01 (SSID='x' freq=1)", neg,
                "wlan0: CTRL-EVENT-CONNECTED - Connection to 02:00:00:00:00:01 completed [id=0 id_str=]",
                neg, neg, neg,  # periodic PTK rekeys
                "wlan0: Trying to associate with 02:00:00:00:00:02 (SSID='x' freq=1)",  # roam, no disconnect
                "wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:02 reason=3 locally_generated=1"]
        per_ap, _ = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 0)
        self.assertEqual(per_ap["02:00:00:00:00:02"]["m3rtx"], 0)

    def test_rekeys_at_the_end_of_the_window_do_not_count(self):
        neg = "wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]"
        per_ap, _ = apcount.count([neg, neg, neg])
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 0)


class ReasonTests(unittest.TestCase):
    NEG = "wlan0: WPA: Key negotiation completed with 02:00:00:00:00:01 [PTK=CCMP GTK=CCMP]"
    START = ["wlan0: Trying to associate with 02:00:00:00:00:01 (SSID='x' freq=1)", NEG,
             "wlan0: CTRL-EVENT-CONNECTED - Connection to 02:00:00:00:00:01 completed [id=0 id_str=]"]

    def test_rekeys_then_a_non_handshake_disconnect_do_not_count(self):
        # The reviewer's case: a long-lived link rekeys, then drops for
        # another reason (here reason=3). Those repeats were not lost msg 4s.
        msgs = self.START + [self.NEG] * 5 + ["wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:01 reason=3"]
        per_ap, _ = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 0)

    def test_repeats_before_a_handshake_timeout_count(self):
        msgs = self.START + [self.NEG] * 2 + ["wlan0: CTRL-EVENT-DISCONNECTED bssid=02:00:00:00:00:01 reason=15"]
        per_ap, _ = apcount.count(msgs)
        self.assertEqual(per_ap["02:00:00:00:00:01"]["m3rtx"], 2)

    def test_missing_dir_is_a_usage_error(self):
        with self.assertRaises(SystemExit) as cm, contextlib.redirect_stderr(io.StringIO()):
            apcount.main(["--from", "2026-01-01T00:00", "--to", "2026-01-01T01:00", "--dir", "/nonexistent/fl"])
        self.assertEqual(cm.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
