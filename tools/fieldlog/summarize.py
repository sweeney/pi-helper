#!/usr/bin/env python3
"""Summarise fieldlog data for a recent window, one block per host.

  summarize.py [--dir field-data] [--minutes 60]

Prints markdown: disconnects by reason and BSSID, WRONG_KEY / no-secrets
counts, pi-helper and watchdog actions, reachability changes, reboots, the
signal/level range and the BSSIDs seen, plus how long wifi was down (from
pi-helper's own wifi state changes, which it logs whether or not another link
such as Tailscale keeps the overall status connected).
"""

import argparse
import collections
import datetime as dt
import glob
import json
import os
import sys

from fieldlog import WIFI_STATE


def load(path_glob, since):
    rows = []
    for p in sorted(glob.glob(path_glob)):
        with open(p) as f:
            for line in f:
                try:
                    r = json.loads(line)
                except ValueError:
                    continue
                ts = r.get("ts")
                if ts and ts >= since:
                    rows.append(r)
    rows.sort(key=lambda r: r["ts"])
    return rows


def hhmm(ts):
    return dt.datetime.fromisoformat(ts).astimezone().strftime("%H:%M:%S")


def summarize_host(d, host, since):
    ev = load(os.path.join(d, host, "20*", "events.jsonl"), since)
    snaps = load(os.path.join(d, host, "20*", "snapshots.jsonl"), since)
    out = [f"**{host}**"]
    if not snaps:
        return out + ["- no data in window"]
    ok = [s for s in snaps if s.get("ssh_ok")]
    out.append(f"- polls {len(snaps)}, ssh ok {len(ok)}")
    if not ok:
        return out
    lv = [s["wireless"]["level_dbm"] for s in ok if (s.get("wireless") or {}).get("level_dbm") is not None]
    sig = [s["signal"] for s in ok if s.get("signal") is not None]
    bss = collections.Counter(s.get("bssid") for s in ok)
    if lv:
        out.append(f"- level {min(lv):.0f}..{max(lv):.0f} dBm, signal {min(sig) if sig else '?'}..{max(sig) if sig else '?'}%")
    out.append("- BSSID by polls: " + ", ".join(f"{b} {n}" for b, n in bss.most_common()))

    # Radio retry-drops (/proc/net/wireless 'retry'): frames the Pi gave up
    # sending. Uses every snapshot with the counter, including stalled polls.
    pts = [(dt.datetime.fromisoformat(r["ts"]), r["wireless"]["retry"]) for r in snaps
           if (r.get("wireless") or {}).get("retry") is not None]
    drops = mins = 0.0
    for (t0, a), (t1, b) in zip(pts, pts[1:]):
        # A fall in the counter means it reset (reassociation): it has
        # counted b since the reset.
        drops += b - a if b >= a else b
        mins += (t1 - t0).total_seconds() / 60
    if mins >= 5:
        out.append(f"- radio retry-drops {drops / mins:.0f}/min ({drops:.0f} over {mins:.0f} min)")

    disc = collections.Counter((e.get("reason"), e.get("bssid")) for e in ev if e["kind"] == "disconnected")
    if disc:
        out.append("- disconnects: " + ", ".join(f"reason={r} @{b} x{n}" for (r, b), n in disc.most_common()))
    else:
        out.append("- disconnects: none")
    wk = sum(1 for e in ev if e["kind"] == "ssid_temp_disabled" and e.get("reason") == "WRONG_KEY")
    ns = sum(1 for e in ev if e["kind"] == "nm_state" and e.get("reason") == "no-secrets")
    rej = sum(1 for e in ev if e["kind"] == "assoc_reject")
    roams = sum(1 for e in ev if e["kind"] == "assoc_attempt")
    out.append(f"- WRONG_KEY {wk}, no-secrets {ns}, assoc-reject {rej}, association attempts {roams}")

    for e in ev:
        if e["kind"] in ("pihelper_wifi", "watchdog", "rebooted", "reachable", "unreachable", "cursor_reset", "brcmfmac_error", "undervoltage"):
            detail = e.get("detail") or e.get("error") or e.get("message", "")[:120]
            out.append(f"- {hhmm(e['ts'])} {e['kind']}: {detail}".rstrip(": "))

    for a, b in wifi_down_spans(ev)[0]:
        secs = (dt.datetime.fromisoformat(b) - dt.datetime.fromisoformat(a)).total_seconds()
        out.append(f"- wifi down {hhmm(a)}–{hhmm(b)} ({secs:.0f}s)")
    down_at = wifi_down_spans(ev)[1]
    if down_at:
        out.append(f"- **wifi down since {hhmm(down_at)} and not back**")
    return out


def wifi_transition(e):
    """The new wifi state from a pi-helper state-change event, or None."""
    if e["kind"] == "pihelper_wifi_state":
        return e.get("new")
    if e["kind"] == "pihelper_status":
        # The status and wifi parts can share one line. Events captured before
        # wifi_new was recorded still carry the message to read it from.
        if "wifi_new" in e:
            return e["wifi_new"]
        if "message" in e:
            m = WIFI_STATE.search(e["message"])
            return m.group("new") if m else None
        return e.get("new")
    return None


def wifi_down_spans(ev):
    """([(down_ts, up_ts), ...], down_ts_if_still_down) from pi-helper's wifi transitions."""
    down_at, spans = None, []
    for e in ev:
        new = wifi_transition(e)
        if new is None:
            continue
        if new == "disconnected":
            down_at = down_at or e["ts"]
        elif new == "connected" and down_at:
            # Only "connected" ends a span: no-hardware (the radio vanished)
            # or any other state still means no wifi.
            spans.append((down_at, e["ts"]))
            down_at = None
    return spans, down_at


def host_dirs(root):
    """Hosts with collected data: directories under root holding <date>/events.jsonl or snapshots.jsonl."""
    return sorted(d for d in os.listdir(root)
                  if glob.glob(os.path.join(root, d, "*", "events.jsonl"))
                  or glob.glob(os.path.join(root, d, "*", "snapshots.jsonl")))


def main(argv=None):
    p = argparse.ArgumentParser()
    p.add_argument("--dir", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "field-data"))
    p.add_argument("--minutes", type=float, default=60)
    p.add_argument("hosts", nargs="*", help="default: every host directory under --dir")
    a = p.parse_args(argv)
    if not os.path.isdir(a.dir):
        p.error(f"--dir {a.dir}: no such directory")
    now = dt.datetime.now(dt.timezone.utc)
    since = (now - dt.timedelta(minutes=a.minutes)).isoformat()
    print(f"### {now.astimezone():%H:%M} (last {a.minutes:.0f} min)")
    for h in a.hosts or host_dirs(a.dir):
        print("\n".join(summarize_host(a.dir, h, since)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
