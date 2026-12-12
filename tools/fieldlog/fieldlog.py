#!/usr/bin/env python3
"""Read-only field logger for Pi wifi behaviour.

Polls each Pi over SSH every --interval seconds and records, per host:

  snapshots.jsonl  one line per poll: Mac-side reachability, boot id, link
                   quality/level from /proc/net/wireless, the BSSID in use and
                   the cached scan list, wlan0 counters, throttling, and the
                   pi-helper env file.
  journal.jsonl    every journal entry since the last poll (whole system, so
                   1-Wire and app logs are kept for correlation), raw
                   `journalctl -o json`.
  events.jsonl     wifi-relevant events derived from the journal and from
                   reachability/boot changes.

Notable events are also printed to stdout, one line each, so a watcher can
stream them. Each line starts with the local date and time, so a long-running
log can't be misread across midnight.

Nothing on the Pi is changed: the remote side runs only cat, nmcli read
commands (scan list with --rescan no, so no scan is triggered), vcgencmd and
journalctl. The journal cursor is kept locally, so a Pi that drops off wifi
loses no entries as long as it does not reboot (its journal is volatile).

Usage:
  fieldlog.py [--out DIR] [--interval S] [--once] [--check] HOST[=SSH_TARGET]...
"""

import argparse
import atexit
import datetime as dt
import json
import os
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time

REMOTE_SCRIPT = r"""
C="${1:-}"
echo "@@boot"; cat /proc/sys/kernel/random/boot_id
echo "@@uptime"; cut -d' ' -f1 /proc/uptime
echo "@@wireless"; tail -n +3 /proc/net/wireless
echo "@@station"; PATH="$PATH:/usr/sbin:/sbin" iw dev wlan0 station dump 2>&1
echo "@@stats"
for f in rx_packets rx_errors rx_dropped tx_packets tx_errors tx_dropped; do
  printf '%s=%s\n' "$f" "$(cat /sys/class/net/wlan0/statistics/$f 2>/dev/null)"
done
# TCP retransmits/timeouts: the Pi's view of uplink loss (wlan0 tx_errors stays 0
# even when frames die in the air).
awk '$1=="Tcp:" && !h {split($0,k); h=1; next} $1=="Tcp:" {for(i=2;i<=NF;i++) if(k[i]=="OutSegs"||k[i]=="RetransSegs") print "tcp_" k[i] "=" $i}' /proc/net/snmp 2>/dev/null
awk '$1=="TcpExt:" && !h {split($0,k); h=1; next} $1=="TcpExt:" {for(i=2;i<=NF;i++) if(k[i]=="TCPTimeouts"||k[i]=="TCPLostRetransmit") print "tcp_" k[i] "=" $i}' /proc/net/netstat 2>/dev/null
echo "@@nmdev"; nmcli -t -f GENERAL.STATE,GENERAL.CONNECTION,IP4.ADDRESS dev show wlan0 2>&1
echo "@@scan"; nmcli -t -f IN-USE,BSSID,CHAN,FREQ,SIGNAL,SSID dev wifi list --rescan no 2>&1
echo "@@throttled"; vcgencmd get_throttled 2>&1
echo "@@env"; cat /run/pi-helper.env 2>&1
echo "@@journal"
if [ -n "$C" ] && journalctl -q -n 0 --after-cursor="$C" >/dev/null 2>&1; then
  journalctl -o json --no-pager --after-cursor="$C"
else
  echo '{"__fieldlog":"cursor-reset"}'
  # First pull, or the cursor is gone: the end of this boot only, so a
  # long-running Pi doesn't send its whole boot over a stalled link.
  journalctl -o json --no-pager -b -n 5000
fi
"""

# ---------------------------------------------------------------------------
# Parsing (pure functions; covered by test_fieldlog.py)
# ---------------------------------------------------------------------------


def parse_uptime(text):
    """Seconds from /proc/uptime's first field, or None (never NaN, which
    isn't valid JSON)."""
    try:
        return float(text.split()[0])
    except (IndexError, ValueError):
        return None


def split_sections(text):
    """Split remote output on '@@name' marker lines into {name: body}."""
    sections, name, buf = {}, None, []
    for line in text.splitlines():
        m = re.fullmatch(r"@@(\w+)", line)
        if m:
            if name is not None:
                sections[name] = "\n".join(buf)
            name, buf = m.group(1), []
        else:
            buf.append(line)
    if name is not None:
        sections[name] = "\n".join(buf)
    return sections


def parse_wireless(body):
    """/proc/net/wireless data line -> {link, level, noise, retry, missed_beacon}."""
    for line in body.splitlines():
        if line.strip().startswith("wlan0:"):
            f = line.split()
            try:
                return {
                    "link": float(f[2].rstrip(".")),
                    "level_dbm": float(f[3].rstrip(".")),
                    "noise": float(f[4].rstrip(".")),
                    "retry": int(f[8]),
                    "missed_beacon": int(f[10]),
                }
            except (IndexError, ValueError):
                return {"raw": line}
    return None


# STATION_PROBE is what a stall probe asks for: a few hundred bytes, so it
# still gets through when bulk TCP doesn't. "tx failed" counts frames the Pi
# gave up on after every retry (the AP never ACKed them), and the bitrates
# show the Pi's rate control backing off: the Pi's own view of uplink loss.
STATION_PROBE = ("tail -n1 /proc/net/wireless; "
                 "PATH=\"$PATH:/usr/sbin:/sbin\" iw dev wlan0 station dump 2>/dev/null"
                 " | grep -E 'tx (failed|retries|packets)|rx (packets|drop)|beacon loss|bitrate|signal:'")

_STATION_INTS = {
    "tx failed": "tx_failed", "tx retries": "tx_retries", "tx packets": "tx_packets",
    "rx packets": "rx_packets", "rx drop misc": "rx_drop_misc", "beacon loss": "beacon_loss",
}


def parse_station(body):
    """`iw dev wlan0 station dump` -> counters, signal and bitrates, or None.

    Fields vary by driver (brcmfmac reports no tx retries), so only what is
    present is returned."""
    out = {}
    for line in body.splitlines():
        if ":" not in line:
            continue
        k, v = (x.strip() for x in line.split(":", 1))
        if k in _STATION_INTS:
            try:
                out[_STATION_INTS[k]] = int(v.split()[0])
            except (IndexError, ValueError):
                pass
        elif k == "signal":
            try:
                out["signal_dbm"] = int(v.split()[0])
            except (IndexError, ValueError):
                pass
        elif k in ("tx bitrate", "rx bitrate"):
            try:
                out[k.replace(" ", "_") + "_mbps"] = float(v.split()[0])
            except (IndexError, ValueError):
                pass
    return out or None


def parse_kv(body, sep="="):
    out = {}
    for line in body.splitlines():
        if sep in line:
            k, v = line.split(sep, 1)
            out[k.strip()] = v.strip()
    return out


def parse_scan(body):
    """nmcli -t scan list (BSSID colons are escaped as '\\:')."""
    aps = []
    for line in body.splitlines():
        parts = re.split(r"(?<!\\):", line)
        if len(parts) < 6:
            continue
        in_use, bssid, chan, freq, sig, ssid = parts[:6]
        try:
            sig = int(sig)
        except ValueError:
            continue
        aps.append({
            "in_use": in_use.strip() == "*",
            "bssid": bssid.replace("\\:", ":").lower(),
            "chan": chan,
            "freq": freq,
            "signal": sig,
            "ssid": ssid.replace("\\:", ":"),
        })
    return aps


def parse_journal(body):
    """Return (entries, cursor_reset) from `journalctl -o json` output."""
    entries, reset = [], False
    for line in body.splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if e.get("__fieldlog") == "cursor-reset":
            reset = True
            continue
        entries.append(e)
    return entries, reset


def _msg(entry):
    m = entry.get("MESSAGE", "")
    if isinstance(m, list):  # journald encodes non-UTF8 messages as byte arrays
        try:
            m = bytes(m).decode("utf-8", "replace")
        except (TypeError, ValueError):
            m = ""
    return m or ""


# (kind, regex, notable) — notable events are printed to stdout as well.
EVENT_PATTERNS = [
    ("disconnected", re.compile(r"CTRL-EVENT-DISCONNECTED bssid=(?P<bssid>\S+) reason=(?P<reason>\d+)(?P<local> locally_generated=1)?"), True),
    ("connected", re.compile(r"CTRL-EVENT-CONNECTED - Connection to (?P<bssid>\S+) completed"), True),
    ("assoc_reject", re.compile(r"CTRL-EVENT-ASSOC-REJECT bssid=(?P<bssid>\S+) status_code=(?P<status>\d+)"), True),
    ("ssid_temp_disabled", re.compile(r"CTRL-EVENT-SSID-TEMP-DISABLED .*auth_failures=(?P<failures>\d+) duration=(?P<duration>\d+) reason=(?P<reason>\S+)"), True),
    ("ssid_reenabled", re.compile(r"CTRL-EVENT-SSID-REENABLED"), False),
    ("assoc_attempt", re.compile(r"Trying to associate with (?P<bssid>\S+) \(SSID='(?P<ssid>[^']*)' freq=(?P<freq>\d+)"), False),
    ("beacon_loss", re.compile(r"CTRL-EVENT-BEACON-LOSS|beacon loss", re.I), True),
    ("nm_state", re.compile(r"device \(wlan0\): state change: (?P<old>[\w-]+) -> (?P<new>[\w-]+) \(reason '(?P<reason>[^']*)'"), False),
    ("pihelper_wifi", re.compile(r"\d\d:\d\d:\d\d wifi: (?P<detail>.*(?:recovery|disconnected|brought up|failed).*)"), True),
    ("pihelper_status", re.compile(r"network: state changed: status: (?P<old>\w+) → (?P<new>\w+)"), True),
    # With another link up (Tailscale, ethernet) the overall status stays
    # connected, so a wifi drop logs only the wifi part.
    ("pihelper_wifi_state", re.compile(r"network: state changed: .*?\bwifi: (?P<old>[\w-]+) → (?P<new>[\w-]+)"), True),
    # The missing txcap/clm blob notices appear on every boot and are harmless.
    ("brcmfmac_error", re.compile(r"brcmf\w*:(?!.*no (?:txcap|clm)_blob).*(?:err|fail|timeout|timed out)", re.I), True),
    ("undervoltage", re.compile(r"[Uu]nder-?voltage"), True),
    ("w1", re.compile(r"\bw1[_ ]|1-?wire", re.I), False),
]

WIFI_STATE = next(rx for kind, rx, _ in EVENT_PATTERNS if kind == "pihelper_wifi_state")

# NM transitions worth surfacing among the many nm_state lines.
NOTABLE_NM_STATES = {"failed", "activated", "unavailable"}


def entry_time(entry):
    us = entry.get("__REALTIME_TIMESTAMP")
    try:
        return dt.datetime.fromtimestamp(int(us) / 1e6, dt.timezone.utc)
    except (TypeError, ValueError):
        return None


def extract_events(entries):
    """Derive wifi events from journal entries. Returns list of (event, notable)."""
    out = []
    for e in entries:
        msg = _msg(e)
        if not msg:
            continue
        # Any other wifi fixer running on the host (e.g. a temporary
        # wifi-watchdog-* unit): every line it logs is an action worth seeing,
        # and must not be mistaken for pi-helper's own recovery.
        if (e.get("_SYSTEMD_UNIT") or "").startswith("wifi-watchdog"):
            ts = entry_time(e)
            out.append(({"ts": ts.isoformat() if ts else None, "mono_us": e.get("__MONOTONIC_TIMESTAMP"),
                         "boot": e.get("_BOOT_ID"), "kind": "watchdog", "source": e.get("_SYSTEMD_UNIT"),
                         "detail": msg[:200], "message": msg}, True))
            continue
        for kind, rx, notable in EVENT_PATTERNS:
            m = rx.search(msg)
            if not m:
                continue
            ts = entry_time(e)
            ev = {
                "ts": ts.isoformat() if ts else None,
                "mono_us": e.get("__MONOTONIC_TIMESTAMP"),
                "boot": e.get("_BOOT_ID"),
                "kind": kind,
                "source": e.get("SYSLOG_IDENTIFIER") or e.get("_COMM"),
                **{k: v for k, v in m.groupdict().items() if v is not None},
                "message": msg,
            }
            if kind == "disconnected":
                ev["locally_generated"] = bool(m.group("local"))
                ev.pop("local", None)
            if kind == "pihelper_status" and (w := WIFI_STATE.search(msg)):
                # One line can carry both the overall status and wifi changes.
                ev["wifi_old"], ev["wifi_new"] = w.group("old"), w.group("new")
            if kind == "nm_state":
                # need-auth is passed through on every normal activation; it only
                # matters when an active link falls into it.
                notable = ev["old"] == "activated" or ev["new"] in NOTABLE_NM_STATES
            out.append((ev, notable))
            break
    return out


# ---------------------------------------------------------------------------
# Collection
# ---------------------------------------------------------------------------


def network_address(target):
    """The address to ping or connect to for an ssh target: user@host -> host."""
    return target.rsplit("@", 1)[-1]


class Host:
    def __init__(self, name, target, outdir):
        self.name, self.target = name, target
        self.addr = network_address(target)  # for ping and the raw socket
        self.dir = os.path.join(outdir, name)
        self.state_path = os.path.join(self.dir, "state.json")
        self.state = {"cursor": None, "boot": None, "reachable": None}
        if os.path.exists(self.state_path):
            with open(self.state_path) as f:
                self.state.update(json.load(f))

    def save_state(self):
        os.makedirs(self.dir, exist_ok=True)
        tmp = self.state_path + ".tmp"
        with open(tmp, "w") as f:
            json.dump(self.state, f)
        os.replace(tmp, self.state_path)

    def append(self, kind, records):
        if not records:
            return
        day = dt.datetime.now().strftime("%Y-%m-%d")
        d = os.path.join(self.dir, day)
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, kind + ".jsonl"), "a") as f:
            for r in records:
                f.write(json.dumps(r, separators=(",", ":"), ensure_ascii=False) + "\n")


def ping_argv(target, timeout=2, platform=None):
    """One echo request with an overall timeout. The timeout flag differs:
    -t is the timeout on macOS but the TTL on Linux, which uses -W."""
    platform = platform or sys.platform
    if platform == "darwin":
        return ["ping", "-c", "1", "-t", str(timeout), target]
    if platform.startswith("linux"):
        return ["ping", "-c", "1", "-W", str(timeout), target]
    raise ValueError(f"unsupported platform {platform!r}: macOS or Linux only")


def ping_big_argv(target, size=1472, timeout=2, platform=None):
    """A don't-fragment ping with a full-MTU payload. -D is don't-fragment on
    macOS but "print timestamps" on Linux, which uses -M do."""
    platform = platform or sys.platform
    if platform == "darwin":
        return ["ping", "-c", "1", "-t", str(timeout), "-D", "-s", str(size), target]
    if platform.startswith("linux"):
        return ["ping", "-c", "1", "-W", str(timeout), "-M", "do", "-s", str(size), target]
    raise ValueError(f"unsupported platform {platform!r}: macOS or Linux only")


def ping(target, timeout=2):
    t0 = time.monotonic()
    try:
        r = subprocess.run(ping_argv(target, timeout),
                           capture_output=True, text=True, timeout=timeout + 3)
    except subprocess.TimeoutExpired:
        return None
    if r.returncode != 0:
        return None
    m = re.search(r"time=([\d.]+) ms", r.stdout)
    return float(m.group(1)) if m else round((time.monotonic() - t0) * 1000, 1)


def ping_big(target, size=1472):
    """One don't-fragment ping with a full-MTU payload."""
    try:
        r = subprocess.run(ping_big_argv(target, size),
                           capture_output=True, text=True, timeout=5)
    except subprocess.TimeoutExpired:
        return None
    m = re.search(r"time=([\d.]+) ms", r.stdout) if r.returncode == 0 else None
    return float(m.group(1)) if m else None


def ssh_banner(target, timeout=5):
    """Seconds until a fresh TCP connection to port 22 yields the SSH banner, or None."""
    import socket
    t0 = time.monotonic()
    try:
        with socket.create_connection((target, 22), timeout=timeout) as sock:
            sock.settimeout(timeout)
            data = sock.recv(64)
        return round(time.monotonic() - t0, 3) if data.startswith(b"SSH-") else None
    except OSError:
        return None


def _text(b):
    if b is None:
        return ""
    return b.decode("utf-8", "replace") if isinstance(b, (bytes, bytearray)) else str(b)


def ssh_probe(target, remote_cmd, expect_bytes=None, timeout=25, trace=False):
    """Run one fresh, unshared SSH command with no stdin. Returns
    {"s": seconds, "ok": bool, "bytes": n}: tells a payload- or
    direction-dependent stall apart from SSH as a whole stalling."""
    t0 = time.monotonic()
    try:
        r = subprocess.run(["ssh"] + (["-vv"] if trace else []) + ["-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
                            "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2",
                            "-o", "ControlMaster=no", "-o", "ControlPath=none", "-n",
                            "--", target, remote_cmd],
                           capture_output=True, timeout=timeout)
        n = len(r.stdout)
        ok = r.returncode == 0 and (expect_bytes is None or n >= expect_bytes)
        err = _text(r.stderr).splitlines()
    except subprocess.TimeoutExpired as e:
        n, ok = 0, False
        err = _text(e.stderr).splitlines()
    out = {"s": round(time.monotonic() - t0, 2), "ok": ok, "bytes": n}
    if ok and n <= 2048:
        out["stdout"] = _text(r.stdout)
    if trace and not ok:
        # Where in the protocol it stopped: the last few debug lines.
        out["trace_tail"] = [l[:160] for l in err[-8:]]
    return out


def ssh_args(target, ctl_dir, shared=True):
    args = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
            "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2"]
    if shared:
        args += ["-o", "ControlMaster=auto", "-o", f"ControlPath={ctl_dir}/%n",
                 "-o", "ControlPersist=120"]
    else:
        args += ["-o", "ControlMaster=no", "-o", "ControlPath=none"]
    return args + ["--", target]  # "--": a target is never parsed as an option


# ssh stderr when the network, not the session, failed (macOS, then Linux wording).
NETWORK_FAILURES = ("Operation timed out", "Connection timed out", "No route to host")


def is_network_failure(stderr):
    return any(s in stderr for s in NETWORK_FAILURES)


def run_remote(target, ctl_dir, cursor):
    """Run the collection script; retry once unshared if the shared master
    failed, so a dead control socket is not mistaken for an unreachable Pi.
    Returns (ok, stdout, error, attempts)."""
    err = ""
    durations = []
    for attempt, shared in enumerate((True, False), 1):
        t0 = time.monotonic()
        try:
            r = subprocess.run(ssh_args(target, ctl_dir, shared) + ["sh", "-s", "--", shlex.quote(cursor or "")],
                               input=REMOTE_SCRIPT, capture_output=True, text=True, timeout=60)
        except subprocess.TimeoutExpired:
            durations.append(round(time.monotonic() - t0, 1))
            err = "ssh timeout"
            continue
        durations.append(round(time.monotonic() - t0, 1))
        if r.returncode == 0:
            return True, r.stdout, "", attempt
        err = f"exit {r.returncode}: {r.stderr.strip()} (tries took {durations}s)"
        if is_network_failure(r.stderr):
            break  # a real network failure; the unshared retry would only add 10s
    return False, "", err, attempt


def poll(host, ctl_dir, emit, write=True):
    now = dt.datetime.now(dt.timezone.utc)
    snap = {"ts": now.isoformat(), "host": host.name, "ping_ms": ping(host.addr)}
    cursor = host.state.get("cursor")
    ok, out, err, tries = run_remote(host.target, ctl_dir, cursor)
    snap["ssh_ok"] = ok
    if tries > 1:
        snap["ssh_tries"] = tries
    reachable = ok
    events = []

    if reachable != host.state.get("reachable"):
        kind = "reachable" if reachable else "unreachable"
        ev = {"ts": now.isoformat(), "kind": kind, "source": "fieldlog",
              "ping_ms": snap["ping_ms"], **({} if ok else {"error": err[-200:]})}
        events.append((ev, host.state.get("reachable") is not None or not reachable))
        host.state["reachable"] = reachable

    if ok:
        s = split_sections(out)
        boot = s.get("boot", "").strip()
        snap["boot"] = boot
        snap["uptime_s"] = parse_uptime(s.get("uptime", ""))
        snap["wireless"] = parse_wireless(s.get("wireless", ""))
        snap["station"] = parse_station(s.get("station", ""))
        snap["stats"] = {k: int(v) for k, v in parse_kv(s.get("stats", "")).items() if v.isdigit()}
        snap["nm"] = parse_kv(s.get("nmdev", ""), ":")
        scan = parse_scan(s.get("scan", ""))
        cur = next((a for a in scan if a["in_use"]), None)
        snap["bssid"] = cur["bssid"] if cur else None
        snap["signal"] = cur["signal"] if cur else None
        snap["chan"] = cur["chan"] if cur else None
        snap["scan"] = scan
        snap["throttled"] = s.get("throttled", "").strip().removeprefix("throttled=")
        snap["env"] = parse_kv(s.get("env", ""))
        entries, reset = parse_journal(s.get("journal", ""))
        prev_boot = host.state.get("boot")
        if prev_boot and boot and prev_boot != boot:
            events.append(({"ts": now.isoformat(), "kind": "rebooted", "source": "fieldlog",
                            "old_boot": prev_boot, "new_boot": boot,
                            "uptime_s": snap["uptime_s"]}, True))
        elif reset and cursor:
            events.append(({"ts": now.isoformat(), "kind": "cursor_reset", "source": "fieldlog"}, True))
        host.state["boot"] = boot
        events.extend(extract_events(entries))
        if write:
            host.append("journal", entries)
        if entries:
            host.state["cursor"] = entries[-1].get("__CURSOR") or host.state.get("cursor")
        snap["journal_entries"] = len(entries)
    else:
        snap["error"] = err[-300:]
        # Was the host answering small packets right after SSH gave up? Tells
        # a path/TCP stall (pings fine) apart from the host being off the air.
        burst = [ping(host.addr, timeout=1) for _ in range(5)]
        snap["ping_burst_ms"] = burst
        if any(b is not None for b in burst):
            # The host answers pings but SSH failed: a TCP stall, not a host
            # that is off the air. Check full-size frames (MTU), whether a
            # fresh TCP connection reaches the SSH banner, and whether a tiny
            # SSH command or a 64 KB download from the Pi gets through.
            # Skipped for hosts that are simply down: these probes take ~30s
            # and would stretch every host's poll interval.
            snap["ping_df1472_ms"] = [ping_big(host.addr) for _ in range(3)]
            snap["banner_s"] = ssh_banner(host.addr)
            # A few hundred bytes back: still gets through a bulk stall, and
            # gives the radio's retry-drop counter exactly when it matters.
            snap["probe_tiny"] = ssh_probe(host.target, STATION_PROBE, trace=True)
            if snap["probe_tiny"].get("ok"):
                tiny = snap["probe_tiny"].pop("stdout", "")
                w = parse_wireless(tiny)
                if w:
                    snap["wireless"] = w
                st = parse_station(tiny)
                if st:
                    snap["station"] = st
            snap["probe_down64k"] = ssh_probe(host.target, "head -c 65536 /dev/zero", expect_bytes=65536)
        if events and events[0][0]["kind"] == "unreachable":
            events[0][0]["ping_burst_ms"] = burst
            for k in ("ping_df1472_ms", "banner_s", "probe_tiny", "probe_down64k"):
                if k in snap:
                    events[0][0][k] = snap[k]

    for ev, _ in events:
        ev["host"] = host.name
    if write:
        host.append("snapshots", [snap])
        host.append("events", [ev for ev, _ in events])
        host.save_state()
    for ev, notable in events:
        if notable:
            emit(format_event(ev))
    return snap, events


# Printed lines carry the date: a log that runs for days must not be read
# by clock time alone.
STAMP = "%Y-%m-%d %H:%M:%S"


def stamp():
    return dt.datetime.now().strftime(STAMP)


def format_event(ev):
    ts = ev.get("ts") or ""
    try:
        ts = dt.datetime.fromisoformat(ts).astimezone().strftime(STAMP)
    except ValueError:
        pass
    detail = {k: v for k, v in ev.items()
              if k not in ("ts", "host", "kind", "message", "boot", "mono_us", "source")}
    extra = " ".join(f"{k}={v}" for k, v in detail.items())
    return f"{ts} {ev.get('host')} {ev['kind']} {extra}".rstrip()


HOST_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]*")


def parse_host_arg(arg):
    """NAME or NAME=SSH_TARGET -> (name, target). NAME becomes a directory
    under --out, so it is restricted to [A-Za-z0-9._-] (no leading dot, so
    no '..'); a target starting with '-' is refused rather than risk ssh or
    ping reading it as an option."""
    name, _, target = arg.partition("=")
    target = target or name
    if not HOST_NAME.fullmatch(name):
        raise ValueError(f"bad host name {name!r}: use letters, digits, '.', '_' and '-', not starting with '.' or '-'")
    if target.startswith("-") or not target or any(c.isspace() for c in target):
        raise ValueError(f"bad ssh target {target!r}")
    return name, target


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("hosts", nargs="+", help="NAME or NAME=SSH_TARGET")
    p.add_argument("--out", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "field-data"))
    p.add_argument("--interval", type=float, default=30)
    p.add_argument("--once", action="store_true", help="poll once and exit")
    p.add_argument("--check", action="store_true",
                   help="poll once, print a summary per host, write nothing")
    a = p.parse_args(argv)

    if not (sys.platform == "darwin" or sys.platform.startswith("linux")):
        p.error(f"unsupported platform {sys.platform}: macOS or Linux only")
    out = os.path.abspath(a.out)
    hosts = []
    for h in a.hosts:
        try:
            name, target = parse_host_arg(h)
        except ValueError as e:
            p.error(str(e))
        hosts.append(Host(name, target, out))
    # Private (0700, unique) directory for the ssh control sockets.
    ctl_dir = tempfile.mkdtemp(prefix="fl-")
    atexit.register(shutil.rmtree, ctl_dir, ignore_errors=True)

    lock = threading.Lock()

    def emit(line):
        with lock:
            print(line, flush=True)

    if a.check:
        for h in hosts:
            snap, evs = poll(h, ctl_dir, lambda _l: None, write=False)
            w = snap.get("wireless") or {}
            print(f"{h.name}: ping={snap['ping_ms']} ssh={snap['ssh_ok']} "
                  f"bssid={snap.get('bssid')} signal={snap.get('signal')} "
                  f"level={w.get('level_dbm')} journal_entries={snap.get('journal_entries')} "
                  f"events={len(evs)}" + (f" error={snap.get('error')}" if not snap["ssh_ok"] else ""))
        return 0

    stop = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    emit(f"{stamp()} fieldlog started hosts={','.join(h.name for h in hosts)} out={out}")
    while not stop.is_set():
        t0 = time.monotonic()
        threads = []
        for h in hosts:
            def run(h=h):
                try:
                    poll(h, ctl_dir, emit)
                except Exception as e:  # keep the logger alive whatever one host does
                    emit(f"{stamp()} {h.name} fieldlog_error {type(e).__name__}: {e}")
            t = threading.Thread(target=run, daemon=True)
            t.start()
            threads.append(t)
        for t in threads:
            t.join()
        if a.once:
            break
        stop.wait(max(1.0, a.interval - (time.monotonic() - t0)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
