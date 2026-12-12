"""Tests for fieldlog parsing. Messages are real lines from a deployed Pi,
with BSSIDs, SSID, host and date replaced by placeholders."""

import contextlib
import datetime as dt
import io
import json
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import fieldlog  # noqa: E402

AP1, AP2, AP3 = "02:00:00:00:00:01", "02:00:00:00:00:02", "02:00:00:00:00:03"


def entry(msg, ident="wpa_supplicant", us=1767225600267954):
    return {"MESSAGE": msg, "SYSLOG_IDENTIFIER": ident, "__REALTIME_TIMESTAMP": str(us),
            "__MONOTONIC_TIMESTAMP": "1", "_BOOT_ID": "b1", "__CURSOR": f"s=x;i={us};b=b1"}



# `iw dev wlan0 station dump` as brcmfmac (Pi Zero W) prints it, trimmed.
STATION_DUMP = """Station 02:00:00:00:00:01 (on wlan0)
	inactive time:	0 ms
	rx bytes:	123456
	rx packets:	2345
	tx packets:	3456
	tx failed:	32642
	signal:  	-68 dBm
	tx bitrate:	19.5 MBit/s
	rx bitrate:	72.2 MBit/s MCS 7 short GI
"""
STATION_TAIL = "\n".join(l for l in STATION_DUMP.splitlines() if "failed" in l or "bitrate" in l or "signal" in l)


class TestParseStation(unittest.TestCase):
    def test_brcmfmac_fields(self):
        st = fieldlog.parse_station(STATION_DUMP)
        self.assertEqual(st, {"rx_packets": 2345, "tx_packets": 3456, "tx_failed": 32642,
                              "signal_dbm": -68, "tx_bitrate_mbps": 19.5, "rx_bitrate_mbps": 72.2})

    def test_full_driver_fields(self):
        st = fieldlog.parse_station("\ttx retries:\t17\n\trx drop misc:\t4\n\tbeacon loss:\t2\n")
        self.assertEqual(st, {"tx_retries": 17, "rx_drop_misc": 4, "beacon_loss": 2})

    def test_not_connected_or_missing_iw(self):
        self.assertIsNone(fieldlog.parse_station(""))
        self.assertIsNone(fieldlog.parse_station("bash: iw: command not found"))

class ParseTests(unittest.TestCase):
    def test_sections(self):
        s = fieldlog.split_sections("@@boot\nabc\n@@uptime\n12.5 \n@@journal\n")
        self.assertEqual(s, {"boot": "abc", "uptime": "12.5 ", "journal": ""})

    def test_wireless(self):
        body = " wlan0: 0000   42.  -68.  -256        0      0      0     12      0        0"
        w = fieldlog.parse_wireless(body)
        self.assertEqual(w["link"], 42.0)
        self.assertEqual(w["level_dbm"], -68.0)
        self.assertEqual(w["retry"], 12)
        self.assertEqual(w["missed_beacon"], 0)

    def test_wireless_missing(self):
        self.assertIsNone(fieldlog.parse_wireless(""))

    def test_scan_unescapes_bssid(self):
        body = ("*:02\\:00\\:00\\:00\\:00\\:01:6:2437 MHz:50:example.net\n"
                " :02\\:00\\:00\\:00\\:00\\:02:11:2462 MHz:49:example.net\n"
                "garbage line\n")
        aps = fieldlog.parse_scan(body)
        self.assertEqual(len(aps), 2)
        self.assertTrue(aps[0]["in_use"])
        self.assertEqual(aps[0]["bssid"], AP1)
        self.assertEqual(aps[1]["signal"], 49)
        self.assertEqual(aps[1]["chan"], "11")

    def test_journal_cursor_reset_marker(self):
        body = '{"__fieldlog":"cursor-reset"}\n{"MESSAGE":"hi"}\nnot json\n'
        entries, reset = fieldlog.parse_journal(body)
        self.assertTrue(reset)
        self.assertEqual(entries, [{"MESSAGE": "hi"}])

    def test_byte_array_message(self):
        evs = fieldlog.extract_events([{"MESSAGE": list(b"CTRL-EVENT-BEACON-LOSS"), "__REALTIME_TIMESTAMP": "1"}])
        self.assertEqual(evs[0][0]["kind"], "beacon_loss")


class EventTests(unittest.TestCase):
    """A real outage, in order."""

    SEQUENCE = [
        (f"wlan0: CTRL-EVENT-DISCONNECTED bssid={AP1} reason=34", "wpa_supplicant"),
        (f"wlan0: Trying to associate with {AP2} (SSID='example.net' freq=2437 MHz)", "wpa_supplicant"),
        (f"wlan0: CTRL-EVENT-DISCONNECTED bssid={AP2} reason=15", "wpa_supplicant"),
        ('wlan0: CTRL-EVENT-SSID-TEMP-DISABLED id=0 ssid="example.net" auth_failures=1 duration=10 reason=WRONG_KEY', "wpa_supplicant"),
        ("<info>  [1767225600.3447] device (wlan0): state change: activated -> need-auth (reason 'supplicant-disconnect', managed-type: 'full')", "NetworkManager"),
        ("<info>  [1767225667.0737] device (wlan0): state change: disconnected -> prepare (reason 'none', managed-type: 'full')", "NetworkManager"),
        ("[pi-helper] 2026/01/01 00:02:37 wifi: disconnected, will attempt recovery in 1m0s", "pi-helper"),
        ("[pi-helper] 2026/01/01 00:03:37 wifi: attempting recovery via nmcli connection up", "pi-helper"),
        ("[pi-helper] 2026/01/01 00:03:40 wifi: recovery succeeded", "pi-helper"),
        (f"wlan0: CTRL-EVENT-ASSOC-REJECT bssid=00:00:00:00:00:00 status_code=16", "wpa_supplicant"),
        (f"wlan0: CTRL-EVENT-CONNECTED - Connection to {AP3} completed [id=0 id_str=]", "wpa_supplicant"),
        ("[pi-helper] 2026/01/01 00:03:50 network: state changed: status: disconnected → connected, wifi: disconnected → connected", "pi-helper"),
        ("wlan0: CTRL-EVENT-REGDOM-CHANGE init=COUNTRY_IE type=COUNTRY alpha2=FR", "wpa_supplicant"),
        ("brcmfmac: brcmf_cfg80211_set_power_mgmt: power save disabled", "kernel"),
        ("brcmfmac: brcmf_sdio_readframes: RXHEADER FAILED: -84", "kernel"),
        ("w1_master_driver w1_bus_master1: Attaching one wire slave 28.000000000000", "kernel"),
    ]

    def events(self):
        return fieldlog.extract_events([entry(m, i, 1767225600000000 + n) for n, (m, i) in enumerate(self.SEQUENCE)])

    def test_kinds_in_order(self):
        kinds = [ev["kind"] for ev, _ in self.events()]
        self.assertEqual(kinds, [
            "disconnected", "assoc_attempt", "disconnected", "ssid_temp_disabled",
            "nm_state", "nm_state", "pihelper_wifi", "pihelper_wifi", "pihelper_wifi",
            "assoc_reject", "connected", "pihelper_status", "brcmfmac_error", "w1",
        ])

    def test_fields(self):
        evs = [ev for ev, _ in self.events()]
        self.assertEqual(evs[0]["reason"], "34")
        self.assertFalse(evs[0]["locally_generated"])
        self.assertEqual(evs[0]["bssid"], AP1)
        self.assertEqual(evs[3]["reason"], "WRONG_KEY")
        self.assertEqual(evs[4]["new"], "need-auth")
        self.assertEqual(evs[9]["status"], "16")
        self.assertEqual(evs[11]["new"], "connected")
        self.assertEqual((evs[11]["wifi_old"], evs[11]["wifi_new"]), ("disconnected", "connected"))
        self.assertEqual(evs[0]["ts"], "2026-01-01T00:00:00+00:00")

    def test_notable(self):
        notable = {ev["kind"] + ":" + ev.get("new", "") for ev, n in self.events() if n}
        self.assertIn("nm_state:need-auth", notable)
        self.assertNotIn("nm_state:prepare", notable)
        self.assertNotIn("assoc_attempt:", notable)
        self.assertNotIn("w1:", notable)
        self.assertIn("brcmfmac_error:", notable)

    def test_routine_need_auth_not_notable(self):
        evs = fieldlog.extract_events([entry("<info>  [1.0] device (wlan0): state change: config -> need-auth (reason 'none', managed-type: 'full')", "NetworkManager")])
        self.assertFalse(evs[0][1])

    def test_txcap_blob_is_not_an_error(self):
        evs = fieldlog.extract_events([entry("brcmfmac: brcmf_c_process_txcap_blob: no txcap_blob available (err=-2)", "kernel")])
        self.assertEqual(evs, [])

    def test_power_save_message_is_not_an_error(self):
        evs = fieldlog.extract_events([entry("brcmfmac: brcmf_cfg80211_set_power_mgmt: power save disabled", "kernel")])
        self.assertEqual(evs, [])

    def test_watchdog_unit_lines_are_tagged(self):
        e = entry("4 consecutive gateway ping misses; running nmcli connection up", "pi_wifi_watchdog.sh")
        e["_SYSTEMD_UNIT"] = "wifi-watchdog-tmp.service"
        evs = fieldlog.extract_events([e])
        self.assertEqual(evs[0][0]["kind"], "watchdog")
        self.assertTrue(evs[0][1])

    def test_watchdog_kind_not_used_for_other_units(self):
        evs = fieldlog.extract_events([entry("cache miss while recovering", "someapp")])
        self.assertEqual(evs, [])

    def test_locally_generated(self):
        evs = fieldlog.extract_events([entry(f"wlan0: CTRL-EVENT-DISCONNECTED bssid={AP1} reason=3 locally_generated=1")])
        self.assertTrue(evs[0][0]["locally_generated"])
        self.assertNotIn("local", evs[0][0])

    def test_wifi_drop_with_another_link_up(self):
        # Tailscale keeps the overall status connected: no "status:" part.
        msg = "[pi-helper] 2026/01/01 00:03:50 network: state changed: wifi: connected → disconnected, ip: 192.0.2.1 → 100.64.0.1, type: wifi →"
        evs = fieldlog.extract_events([entry(msg, "pi-helper")])
        self.assertEqual(len(evs), 1)
        ev, notable = evs[0]
        self.assertEqual((ev["kind"], ev["old"], ev["new"]), ("pihelper_wifi_state", "connected", "disconnected"))
        self.assertTrue(notable)

    def test_wifi_state_not_taken_from_other_fields(self):
        msg = "[pi-helper] network: state changed: ip: 192.0.2.1 → 100.64.0.1, type: wifi →"
        self.assertEqual(fieldlog.extract_events([entry(msg, "pi-helper")]), [])

    def test_format_event(self):
        ev, _ = self.events()[0]
        ev["host"] = "pi-a"
        line = fieldlog.format_event(ev)
        self.assertIn("pi-a disconnected", line)
        self.assertIn("reason=34", line)
        # The line starts with the full local date and time, not the clock alone.
        when = dt.datetime.fromisoformat(ev["ts"]).astimezone()
        self.assertTrue(line.startswith(when.strftime("%Y-%m-%d %H:%M:%S ")), line)
        self.assertNotIn("CTRL-EVENT", line)


class PlatformTests(unittest.TestCase):
    def test_ping_argv(self):
        self.assertEqual(fieldlog.ping_argv("h", 2, "darwin"), ["ping", "-c", "1", "-t", "2", "h"])
        self.assertEqual(fieldlog.ping_argv("h", 1, "linux"), ["ping", "-c", "1", "-W", "1", "h"])

    def test_ping_big_argv(self):
        self.assertEqual(fieldlog.ping_big_argv("h", 1472, 2, "darwin"),
                         ["ping", "-c", "1", "-t", "2", "-D", "-s", "1472", "h"])
        self.assertEqual(fieldlog.ping_big_argv("h", 1472, 2, "linux"),
                         ["ping", "-c", "1", "-W", "2", "-M", "do", "-s", "1472", "h"])

    def test_other_platforms_refused(self):
        with self.assertRaises(ValueError):
            fieldlog.ping_argv("h", 2, "win32")
        with self.assertRaises(ValueError):
            fieldlog.ping_big_argv("h", platform="freebsd13")

    def test_network_failure_wording(self):
        self.assertTrue(fieldlog.is_network_failure("ssh: connect to host t port 22: Operation timed out"))
        self.assertTrue(fieldlog.is_network_failure("ssh: connect to host t port 22: Connection timed out"))
        self.assertTrue(fieldlog.is_network_failure("ssh: connect to host t port 22: No route to host"))
        self.assertFalse(fieldlog.is_network_failure("Control socket connect(/x/t): No such file or directory"))


class HostArgTests(unittest.TestCase):
    def test_valid(self):
        self.assertEqual(fieldlog.parse_host_arg("pi-a"), ("pi-a", "pi-a"))
        self.assertEqual(fieldlog.parse_host_arg("pi_a.1=user@192.0.2.1"), ("pi_a.1", "user@192.0.2.1"))

    def test_name_cannot_escape_out_dir(self):
        for bad in ["../x", "..", ".", "a/b", "/abs", ".hidden", "-x", "", "a b"]:
            with self.assertRaises(ValueError, msg=bad):
                fieldlog.parse_host_arg(bad + "=t")

    def test_target_cannot_be_an_option(self):
        for bad in ["pi=-oProxyCommand=x", "-oProxyCommand=x", "pi=a b"]:
            with self.assertRaises(ValueError, msg=bad):
                fieldlog.parse_host_arg(bad)

    def test_main_rejects_bad_names_before_doing_anything(self):
        import contextlib
        import io
        orig = fieldlog.subprocess.run
        fieldlog.subprocess.run = lambda *a, **k: self.fail("must not run anything")
        try:
            with contextlib.redirect_stderr(io.StringIO()) as err, self.assertRaises(SystemExit) as cm:
                fieldlog.main(["--check", "../escape=pi"])
        finally:
            fieldlog.subprocess.run = orig
        self.assertEqual(cm.exception.code, 2)
        self.assertIn("bad host name", err.getvalue())

    def test_ssh_argv_ends_options_before_target(self):
        for shared in (True, False):
            args = fieldlog.ssh_args("pi", "/ctl", shared)
            self.assertEqual(args[-2:], ["--", "pi"])


class PollTests(unittest.TestCase):
    """poll() end to end with ssh/ping stubbed: cursor carry, reboot detection."""

    def setUp(self):
        import tempfile
        self.tmp = tempfile.mkdtemp()
        self.orig_run, self.orig_ping = fieldlog.subprocess.run, fieldlog.ping
        fieldlog.ping = lambda *_a, **_k: 3.2
        self.boot = "boot-a"
        self.journal = [entry(f"wlan0: CTRL-EVENT-DISCONNECTED bssid={AP1} reason=34")]
        self.seen_cursors = []

        class R:
            pass

        def fake_run(args, input=None, **_kw):
            self.seen_cursors.append(args[-1])
            r = R()
            r.returncode, r.stderr = 0, ""
            r.stdout = ("@@boot\n" + self.boot + "\n@@uptime\n100.0 0\n@@wireless\n"
                        " wlan0: 0000   42.  -68.  -256 0 0 0 12 0 0\n@@stats\nrx_packets=5\n"
                        "@@nmdev\nGENERAL.STATE:100 (connected)\n@@scan\n*:02\\:00\\:00\\:00\\:00\\:01:6:2437 MHz:50:example.net\n"
                        "@@throttled\nthrottled=0x0\n@@env\nNETWORK_STATUS=connected\n@@journal\n"
                        + "\n".join(json.dumps(e) for e in self.journal) + "\n")
            return r

        fieldlog.subprocess.run = fake_run

    def tearDown(self):
        import shutil
        fieldlog.subprocess.run, fieldlog.ping = self.orig_run, self.orig_ping
        shutil.rmtree(self.tmp)

    def test_cursor_and_reboot(self):
        lines = []
        h = fieldlog.Host("t", "t", self.tmp)
        snap, evs = fieldlog.poll(h, self.tmp, lines.append)
        self.assertEqual(snap["bssid"], AP1)
        self.assertEqual(snap["wireless"]["level_dbm"], -68.0)
        self.assertEqual(snap["throttled"], "0x0")
        self.assertEqual(h.state["cursor"], self.journal[-1]["__CURSOR"])
        self.assertEqual([e["kind"] for e, _ in evs], ["reachable", "disconnected"])

        # Second poll sends the stored cursor; state survives reload from disk.
        self.journal = []
        h2 = fieldlog.Host("t", "t", self.tmp)
        fieldlog.poll(h2, self.tmp, lines.append)
        self.assertIn("b=b1", self.seen_cursors[-1])
        self.assertEqual(h2.state["cursor"], h.state["cursor"])

        # Boot id changes -> rebooted event, printed.
        self.boot = "boot-b"
        _, evs = fieldlog.poll(h2, self.tmp, lines.append)
        self.assertEqual([e["kind"] for e, _ in evs], ["rebooted"])
        self.assertTrue(any(" rebooted " in l for l in lines))

    def test_stall_probe_recovers_wireless_counters(self):
        line = " wlan0: 0000   45.  -65.  -256        0      0      0   6252      0        0\n"
        calls = []

        class R:
            def __init__(self, rc, out, err=""):
                self.returncode, self.stdout, self.stderr = rc, out, err

        def fake_run(argv, **_k):
            calls.append(argv)
            if argv[0] == "ssh" and argv[-1] == fieldlog.STATION_PROBE:
                out = line + "\n" + STATION_TAIL
                return R(0, out.encode() if not _k.get("text") else out)
            return R(255, "", "Timeout, server t not responding.")
        fieldlog.subprocess.run = fake_run
        h = fieldlog.Host("t", "t", self.tmp)
        orig_banner = fieldlog.ssh_banner
        fieldlog.ssh_banner = lambda *_a, **_k: 0.25
        try:
            snap, _ = fieldlog.poll(h, self.tmp, lambda _l: None)
        finally:
            fieldlog.ssh_banner = orig_banner
        self.assertFalse(snap["ssh_ok"])
        self.assertEqual(snap["wireless"]["retry"], 6252)
        self.assertNotIn("stdout", snap["probe_tiny"])
        self.assertEqual(snap["station"]["tx_failed"], 32642)
        self.assertEqual(snap["station"]["tx_bitrate_mbps"], 19.5)
        for argv in calls:
            if argv[0] == "ssh":
                self.assertEqual(argv[argv.index("t") - 1], "--")

    def test_stall_probes_only_when_pings_answer(self):
        class R:
            returncode, stdout, stderr = 255, "", "Timeout, server t not responding."
        fieldlog.subprocess.run = lambda *a, **k: R()
        h = fieldlog.Host("t", "t", self.tmp)
        h.state["reachable"] = True
        orig_banner = fieldlog.ssh_banner
        fieldlog.ssh_banner = lambda *_a, **_k: 0.25
        try:
            snap, evs = fieldlog.poll(h, self.tmp, lambda _l: None)  # ping stub answers 3.2
            self.assertIn("probe_tiny", snap)
            self.assertFalse(snap["probe_tiny"]["ok"])
            self.assertIn("trace_tail", snap["probe_tiny"])
            self.assertEqual(evs[0][0]["banner_s"], 0.25)

            fieldlog.ping = lambda *_a, **_k: None  # host off the air
            snap, _ = fieldlog.poll(h, self.tmp, lambda _l: None)
            self.assertEqual(snap["ping_burst_ms"], [None] * 5)
            self.assertNotIn("probe_tiny", snap)
            self.assertNotIn("banner_s", snap)
        finally:
            fieldlog.ssh_banner = orig_banner

    def test_dead_control_socket_retried_unshared(self):
        calls = []

        class R:
            def __init__(self, rc, out=""):
                self.returncode, self.stdout, self.stderr = rc, out, ""

        good = "@@boot\nboot-a\n@@journal\n"

        def fake_run(args, **_kw):
            calls.append("ControlPath=none" in args)
            return R(255) if len(calls) == 1 else R(0, good)

        fieldlog.subprocess.run = fake_run
        h = fieldlog.Host("t", "t", self.tmp)
        h.state["reachable"] = True
        snap, evs = fieldlog.poll(h, self.tmp, lambda _l: None)
        self.assertTrue(snap["ssh_ok"])
        self.assertEqual(snap["ssh_tries"], 2)
        self.assertEqual(calls, [False, True])
        self.assertEqual(evs, [])

    def test_unreachable_transition(self):
        class R:
            returncode, stdout, stderr = 255, "", "ssh: connect to host t port 22: Operation timed out"
        fieldlog.subprocess.run = lambda *a, **k: R()
        lines = []
        h = fieldlog.Host("t", "t", self.tmp)
        h.state["reachable"] = True
        snap, evs = fieldlog.poll(h, self.tmp, lines.append)
        self.assertFalse(snap["ssh_ok"])
        self.assertEqual(evs[0][0]["kind"], "unreachable")
        self.assertEqual(len(lines), 1)
        # no repeat while still down
        _, evs = fieldlog.poll(h, self.tmp, lines.append)
        self.assertEqual(evs, [])


class FollowUpTests(unittest.TestCase):
    def test_network_address_strips_the_user(self):
        self.assertEqual(fieldlog.network_address("pi@192.0.2.10"), "192.0.2.10")
        self.assertEqual(fieldlog.network_address("pi-b"), "pi-b")
        self.assertEqual(fieldlog.network_address("a@b@host"), "host")

    def test_host_pings_the_address_but_sshes_the_target(self):
        h = fieldlog.Host("pi-b", "pi@192.0.2.10", "/nonexistent")
        self.assertEqual(h.target, "pi@192.0.2.10")
        self.assertEqual(h.addr, "192.0.2.10")

    def test_missing_uptime_is_none_not_nan(self):
        self.assertIsNone(fieldlog.parse_uptime(""))
        self.assertIsNone(fieldlog.parse_uptime("garbage"))
        self.assertEqual(fieldlog.parse_uptime("1234.56 789.0\n"), 1234.56)
        json.dumps({"u": fieldlog.parse_uptime("")}, allow_nan=False)  # valid JSON

    def test_clm_blob_notice_is_not_an_error(self):
        evs = fieldlog.extract_events([{"MESSAGE": "brcmfmac: brcmf_c_process_clm_blob: no clm_blob available (err=-2), device may have limited channels available",
                                        "SYSLOG_IDENTIFIER": "kernel", "__REALTIME_TIMESTAMP": "1"}])
        self.assertFalse([e for e in evs if e[0]["kind"] == "brcmfmac_error"])

    def test_first_journal_pull_is_bounded(self):
        self.assertIn("journalctl -o json --no-pager -b -n 5000", fieldlog.REMOTE_SCRIPT)


if __name__ == "__main__":
    unittest.main()
