"""Tests for scrub.py: nothing identifying survives, structure does."""

import json
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import scrub  # noqa: E402


def e(msg, ident="wpa_supplicant", us=1_000_000, unit=None):
    d = {"MESSAGE": msg, "SYSLOG_IDENTIFIER": ident, "__REALTIME_TIMESTAMP": str(us)}
    if unit:
        d["_SYSTEMD_UNIT"] = unit
    return json.dumps(d)


RAW = [
    e("tailscaled noise 100.101.102.103", "tailscaled", 500_000),
    e("wlan0: Trying to associate with AA:BB:CC:00:11:22 (SSID='home.example' freq=2462 MHz)", us=1_000_000),
    e("wlan0: CTRL-EVENT-DISCONNECTED bssid=aa:bb:cc:00:11:22 reason=15", us=4_500_000),
    e("wlan0: CTRL-EVENT-ASSOC-REJECT bssid=00:00:00:00:00:00 status_code=16", us=5_000_000),
    e("<info>  [1767225600.3447] device (wlan0): state change: need-auth -> failed (reason 'no-secrets', managed-type: 'full')", "NetworkManager", 5_100_000),
    e("[pi-helper] 2026/01/01 16:54:45 wifi: recovery failed: Hint: use 'journalctl -xe NM_CONNECTION=d8c85ef6-151b-3f31-b3d7-b77d7b1a4cf7 + NM_DEVICE=wlan0'", "pi-helper", 6_000_000),
    e("[pi-helper] 2026/01/01 16:36:43 network: state changed: ip: 100.76.130.7 → 10.1.2.93, ssid:  → home.example", "pi-helper", 7_000_000),
    e("2026-01-01T22:27:20+00:00 wifi-watchdog: started on myhost", "bash", 8_000_000, unit="wifi-watchdog-tmp.service"),
    e("brcmfmac: brcmf_sdio_readframes: RXHEADER FAILED: -84", "kernel", 9_000_000),
    e("w1 bus noise", "kernel", 9_500_000),
    e("wlan0: Trying to associate with 11:22:33:44:55:66 (SSID='home.example' freq=2437 MHz)", us=10_000_000),
]


class ScrubTests(unittest.TestCase):
    def rows(self, **kw):
        return scrub.scrub(RAW, ["home.example"], ["myhost"], **kw)

    def test_filters_sources(self):
        srcs = [r["src"] for r in self.rows()]
        self.assertNotIn("tailscaled", srcs)
        self.assertEqual(srcs.count("kernel"), 1)  # brcmfmac kept, w1 dropped
        self.assertIn("watchdog", srcs)

    def test_relative_times(self):
        rows = self.rows()
        self.assertEqual(rows[0]["t"], 0.0)
        self.assertEqual(rows[1]["t"], 3.5)

    def test_nothing_identifying_survives(self):
        blob = json.dumps(self.rows())
        for secret in ["aa:bb:cc", "AA:BB:CC", "11:22:33", "home.example", "myhost", "100.76.130.7",
                       "10.1.2.93", "d8c85ef6", "2026/01/01", "2026-01-01", "1767225600", "16:54:45"]:
            self.assertNotIn(secret, blob, secret)
        scrub.self_check(self.rows())

    def test_mapping_is_consistent(self):
        rows = self.rows()
        self.assertIn("02:00:00:00:00:01", rows[0]["msg"])
        self.assertIn("bssid=02:00:00:00:00:01", rows[1]["msg"])  # same AP, any case
        self.assertIn("02:00:00:00:00:02", rows[-1]["msg"])
        self.assertIn("bssid=00:00:00:00:00:00", rows[2]["msg"])  # null BSSID kept as-is

    def test_ip_ranges(self):
        msg = next(r["msg"] for r in self.rows() if "state changed" in r["msg"])
        self.assertIn("100.64.0.1", msg)  # Tailscale/CGNAT stays recognisable
        self.assertIn("192.0.2.1", msg)
        self.assertIn("ssid:  → example.net", msg)

    def test_since_until(self):
        rows = self.rows(since="reason=15", until="no-secrets")
        self.assertEqual([r["src"] for r in rows], ["wpa_supplicant", "wpa_supplicant", "NetworkManager"])
        self.assertEqual(rows[0]["t"], 0.0)


class TextRuleTests(unittest.TestCase):
    def text(self, msg, ssids=(), hosts=()):
        return scrub.Scrubber(list(ssids), list(hosts)).text(msg)

    def assertClean(self, out, *secrets):
        for secret in secrets:
            self.assertNotIn(secret.lower(), out.lower(), secret)
        self.assertEqual(scrub.leaks(out), [], out)

    def test_ip_buckets_never_collide(self):
        sc = scrub.Scrubber([], [])
        out = sc.text("a 10.0.0.5 b 100.1.2.3 c 100.100.1.1 d 10.0.0.6 e 100.64.9.9")
        self.assertEqual(out, "a 192.0.2.1 b 192.0.2.2 c 100.64.0.1 d 192.0.2.3 e 100.64.0.2")

    def test_ip_placeholders_exhausted(self):
        sc = scrub.Scrubber([], [])
        for i in range(254):
            self.assertEqual(sc.text(f"10.0.{i // 200}.{i % 200 + 1}"), f"192.0.2.{i + 1}")
        with self.assertRaises(ValueError):
            sc.text("10.9.9.9")
        self.assertEqual(sc.text("100.64.5.5"), "100.64.0.1")  # the other bucket is unaffected

    def test_ipv6(self):
        sc = scrub.Scrubber([], [])
        out = sc.text("inet6 fe80::ba27:ebff:fe12:3456/64 and addr:2a02:1234:abcd::1, fe80::ba27:ebff:fe12:3456%wlan0 ::1 ::")
        self.assertEqual(out, "inet6 2001:db8::1/64 and addr:2001:db8::2, 2001:db8::1%wlan0 ::1 ::")
        self.assertClean(out, "ba27", "2a02")

    def test_ipv4_mapped_ipv6(self):
        out = self.text("from ::ffff:10.1.2.3 port 22")
        self.assertEqual(out, "from ::ffff:192.0.2.1 port 22")

    def test_not_ipv6(self):
        for msg in ["Class::method failed", "at 16:54:38", "state: a -> b"]:
            self.assertEqual(self.text(msg), msg)

    def test_long_and_dashed_macs(self):
        sc = scrub.Scrubber([], [])
        out = sc.text("client-id 01:aa:bb:cc:dd:ee:ff, mac AA-BB-CC-DD-EE-FF, bssid aa:bb:cc:dd:ee:ff, "
                      "duid 00:01:00:01:2b:3c:aa:bb:cc:dd:ee:ff")
        self.assertEqual(out, "client-id 01:02:00:00:00:00:01, mac 02-00-00-00-00-01, bssid 02:00:00:00:00:01, "
                              "duid 00:00:00:00:00:00:02:00:00:00:00:01")
        self.assertClean(out, "aa:bb", "AA-BB", "2b:3c")

    def test_eight_octet_client_id_is_not_ipv6(self):
        out = self.text("client-id aa:bb:cc:dd:ee:ff:00:11")
        self.assertEqual(out, "client-id 00:00:02:00:00:00:00:01")

    def test_dates(self):
        for msg in ["at 2026-01-01 16:54:38 ok", "at 2026-01-01T16:54:38.123+00:00 ok", "at Jan 01 16:54:38 ok",
                    "at Jan  1 16:54:38 ok", "at 2026-01-01 16:54:38 UTC ok", "lease until 2026-01-02"]:
            out = self.text(msg)
            self.assertClean(out, "2026", "16:54", "Jan")

    def test_ssid_values(self):
        out = self.text("Trying to associate with 02:00:00:00:00:01 (SSID='Caf\\xc3\\xa9 Wi-Fi' freq=2462 MHz)")
        self.assertIn("(SSID='example.net' freq=2462 MHz)", out)
        out = self.text('CTRL-EVENT-SSID-TEMP-DISABLED id=0 ssid="Bob\'s \\"net\\"" auth_failures=1')
        self.assertIn('ssid="example.net" auth_failures=1', out)
        self.assertClean(out, "Bob")

    def test_ssid_any_case(self):
        out = self.text("connection 'Home-Net' and 'HOME-NET 5G'", ssids=["home-net"])
        self.assertEqual(out, "connection 'example.net' and 'example.net 5G'")

    def test_whole_fqdn_replaced(self):
        out = self.text("ssh to sensorpi.tail1a2b.ts.net, SensorPi-2 and sensorpi; not asensorpi",
                        hosts=["sensorpi"])
        self.assertEqual(out, "ssh to pi, pi-2 and pi; not asensorpi")

    def test_short_names_leave_surrounding_text_alone(self):
        # The reviewer's run with --host pi --ssid home.
        out = self.text("[pi-helper] wifi; /home/user; wifi-watchdog-pi.service; pi.local; homes",
                        ssids=["home"], hosts=["pi"])
        self.assertEqual(out, "[pi-helper] wifi; /example.net/user; wifi-watchdog-pi.service; pi.local; homes")

    def test_host_inside_unit_names_and_domains(self):
        out = self.text("wifi-watchdog-sensorpi.service on sensorpi.home.example.org",
                        hosts=["sensorpi"])
        self.assertEqual(out, "wifi-watchdog-pi.service on pi")

    def test_any_ts_net_name(self):
        out = self.text("peer laptop.tail1a2b.ts.net. ok")
        self.assertEqual(out, "peer host.tailnet.example. ok")
        self.assertClean(out, "tail1a2b")

    def test_upper_case_uuid(self):
        out = self.text("NM_CONNECTION=D8C85EF6-151B-3F31-B3D7-B77D7B1A4CF7")
        self.assertEqual(out, "NM_CONNECTION=00000000-0000-0000-0000-000000000000")

    def test_regdom_country(self):
        out = self.text("CTRL-EVENT-REGDOM-CHANGE init=COUNTRY_IE type=COUNTRY alpha2=FR")
        self.assertEqual(out, "CTRL-EVENT-REGDOM-CHANGE init=COUNTRY_IE type=COUNTRY alpha2=XX")

    def test_placeholders_are_stable(self):
        once = self.text("bssid=02:00:00:00:00:01 ip 192.0.2.1 100.64.0.1 2001:db8::1 alpha2=XX ssid=\"example.net\"")
        self.assertEqual(self.text(once), once)


class SelfCheckTests(unittest.TestCase):
    def test_flags_survivors(self):
        for msg, kind in [("x aa:bb:cc:dd:ee:ff", "MAC"), ("x 10.1.2.3", "IPv4"), ("x 100.64.1.1", "IPv4"),
                          ("x fe80::1", "IPv6"), ("x 2026-01-01", "date"), ("x Dec 06 10:00:00", "date"),
                          ("x 77:01:02:00:00:00:00:01", "MAC")]:
            self.assertEqual([k for k, _ in scrub.leaks(msg)], [kind], msg)

    def test_passes_placeholders(self):
        msg = ("02:00:00:00:00:0a 02-00-00-00-00-01 00:00:00:00:00:00 01:02:00:00:00:00:01 192.0.2.7 "
               "100.64.0.3 0.0.0.0 127.0.0.1 2001:db8::5 ::1 at 16:54:38")
        self.assertEqual(scrub.leaks(msg), [])

    def test_main_refuses_leaky_output(self):
        import contextlib
        import io
        import re
        import tempfile
        from unittest import mock
        with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False) as f:
            f.write(e("wlan0: Associated with aa:bb:cc:dd:ee:ff") + "\n")
        try:
            out, err = io.StringIO(), io.StringIO()
            # Simulate a rule that misses a form: the check must still catch it.
            with mock.patch.object(scrub, "MAC", re.compile(r"(?!x)x")), \
                    contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                rc = scrub.main([f.name])
        finally:
            os.unlink(f.name)
        self.assertEqual(rc, 1)
        self.assertEqual(out.getvalue(), "")
        self.assertIn("survived scrubbing", err.getvalue())

    def test_committed_fixtures_pass_and_are_stable(self):
        here = os.path.dirname(os.path.abspath(__file__))
        for path in [os.path.join(here, "..", "..", "testdata", "field", "uplink-loss-msg4-roam-back.jsonl"),
                     os.path.join(here, "..", "..", "internal", "daemon", "testdata", "stranded-after-failed-recovery.jsonl")]:
            if not os.path.exists(path):
                continue  # the recovery replay fixture ships with the daemon
            with open(path, encoding="utf-8") as f:
                lines = f.readlines()
            rows = [json.loads(l) for l in lines]
            scrub.self_check(rows)
            self.assertEqual(scrub.rescrub(lines), rows, path)


if __name__ == "__main__":
    unittest.main()
