#!/usr/bin/env python3
"""Summarise fieldlog data for a recent window, one block per host.

  summarize.py [--dir field-data] [--minutes 60] [--by-ap [--bucket 10] [--names names.json]] [HOST...]

Prints markdown: disconnects by reason and BSSID, WRONG_KEY / no-secrets
counts, pi-helper and watchdog actions, reachability changes, reboots, the
signal/level range and the BSSIDs seen, plus how long wifi was down (from
pi-helper's own wifi state changes, which it logs whether or not another link
such as Tailscale keeps the overall status connected).

--by-ap adds a table per host: for each --bucket minutes, the share of frames
the Pi gave up sending (station `tx failed` / `tx packets`) and the AP(s) it
was on. --names maps BSSIDs to AP names, as for apcount.py; it holds real
BSSIDs, so keep it under the gitignored field-data/.

The radio keeps a separate set of counters for each AP, so a roam to another
AP and back makes a counter fall and then jump back up. Counters are
therefore differenced per BSSID (see counter_deltas), never as one series.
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


def counter_deltas(points):
    """[(ts, bssid, value), ...] in time order -> [(ts, bssid, delta), ...].

    The radio keeps a counter per AP: after a roam away and back, the value
    picks up where that AP's counter left off. So each point is differenced
    against the last value seen on the same BSSID. A fall on the same BSSID
    means its counter reset (re-association): it has counted `value` since.
    The first point on each BSSID only sets its baseline."""
    last, out = {}, []
    for ts, bssid, v in points:
        if v is None:
            continue
        if bssid in last:
            a = last[bssid]
            out.append((ts, bssid, v - a if v >= a else v))
        last[bssid] = v
    return out


def station_points(snaps, field):
    """(ts, bssid, value) for a station-dump counter, from snapshots that have it."""
    pts = []
    for r in snaps:
        st = r.get("station")
        if isinstance(st, dict) and st.get(field) is not None:
            pts.append((r["ts"], (r.get("bssid") or "").lower(), st[field]))
    return pts


def by_ap_rows(snaps, bucket_min=10, names=None):
    """[(bucket_start "HH:MM", failed, packets, [ap, ...]), ...] from station counters.

    APs are listed by how many polls in the bucket were on each, most first."""
    names = names or {}
    failed = {ts: d for ts, _b, d in counter_deltas(station_points(snaps, "tx_failed"))}
    packets = {ts: d for ts, _b, d in counter_deltas(station_points(snaps, "tx_packets"))}
    buckets = collections.OrderedDict()
    for r in snaps:
        t = dt.datetime.fromisoformat(r["ts"]).astimezone()
        start = t.replace(minute=t.minute - t.minute % bucket_min, second=0, microsecond=0)
        key = start.strftime("%H:%M")
        b = buckets.setdefault(key, [0, 0, collections.Counter()])
        if r["ts"] in failed and r["ts"] in packets:
            b[0] += failed[r["ts"]]
            b[1] += packets[r["ts"]]
        bss = (r.get("bssid") or "").lower()
        if bss:
            b[2][names.get(bss, bss[-5:])] += 1
    return [(k, f, n, [ap for ap, _ in aps.most_common()]) for k, (f, n, aps) in buckets.items()]


def by_ap_table(host, snaps, bucket_min=10, names=None):
    out = [f"**{host}** frames given up per {bucket_min} min", "",
           "| from | tx failed | APs |", "|---|---|---|"]
    rows = by_ap_rows(snaps, bucket_min, names)
    if not rows:
        return out[:1] + ["- no data in window"]
    for k, f, n, aps in rows:
        pct = f"{100 * f / n:.0f}% ({f}/{n})" if n else "–"
        out.append(f"| {k} | {pct} | {'/'.join(aps[:2]) or '?'} |")
    return out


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
    # Differenced per BSSID: a roam away and back is not a burst of drops.
    pts = [(r["ts"], (r.get("bssid") or "").lower(), r["wireless"]["retry"]) for r in snaps
           if (r.get("wireless") or {}).get("retry") is not None]
    drops = sum(d for _ts, _b, d in counter_deltas(pts))
    mins = 0.0
    if len(pts) > 1:
        mins = (dt.datetime.fromisoformat(pts[-1][0]) - dt.datetime.fromisoformat(pts[0][0])).total_seconds() / 60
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
    p.add_argument("--by-ap", action="store_true",
                   help="add a per-bucket table of frames given up, with the AP(s) each Pi was on")
    p.add_argument("--bucket", type=int, default=10, help="--by-ap bucket length in minutes (default 10)")
    p.add_argument("--names", help="JSON file mapping BSSID to AP name (keep it under field-data/)")
    p.add_argument("hosts", nargs="*", help="default: every host directory under --dir")
    a = p.parse_args(argv)
    if not os.path.isdir(a.dir):
        p.error(f"--dir {a.dir}: no such directory")
    if not 1 <= a.bucket <= 60 or 60 % a.bucket:
        p.error("--bucket must divide 60 (1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30 or 60)")
    names = {}
    if a.names:
        with open(a.names) as f:
            names = {k.lower(): v for k, v in json.load(f).items()}
    now = dt.datetime.now(dt.timezone.utc)
    since = (now - dt.timedelta(minutes=a.minutes)).isoformat()
    print(f"### {now.astimezone():%H:%M} (last {a.minutes:.0f} min)")
    for h in a.hosts or host_dirs(a.dir):
        print("\n".join(summarize_host(a.dir, h, since)))
        if a.by_ap:
            snaps = load(os.path.join(a.dir, h, "20*", "snapshots.jsonl"), since)
            print("\n" + "\n".join(by_ap_table(h, snaps, a.bucket, names)) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
