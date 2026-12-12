#!/usr/bin/env python3
"""Watch fieldlog data for two things worth a person's attention.

  watch.py [--dir field-data] [--stall-min 15] [--high 30] [--low 10]
           [--window-min 5] [--state FILE] [--every SECONDS] HOST...

- A long stall: no successful poll of a host for more than --stall-min
  minutes (and a line when it ends).
- The radio's drop rate (/proc/net/wireless 'retry', frames given up per
  minute over the last --window-min minutes) crossing into HIGH above --high
  or back to LOW below --low. The gap between the two keeps a rate hovering
  near one threshold from flapping.

Each run reads the newest snapshots, compares them with the state saved by
the previous run (--state, default <dir>/.watch-state.json) and prints a line
only when something changed, so it can be called from a loop or a monitor
that turns each printed line into an alert. --every repeats it until stopped.

The retry counter is differenced per BSSID (see summarize.counter_deltas): the
radio keeps one per AP, so a roam away and back is not a burst of drops.
"""

import argparse
import datetime as dt
import glob
import json
import os
import sys
import time

from summarize import counter_deltas

STAMP = "%Y-%m-%d %H:%M:%S"


def recent_rows(d, host, n=80):
    """The last n snapshots of the newest day file for host, oldest first."""
    files = sorted(glob.glob(os.path.join(d, host, "20*", "snapshots.jsonl")))
    rows = []
    for path in files[-2:]:  # the newest two days, so midnight doesn't empty the window
        with open(path) as f:
            for line in f:
                try:
                    rows.append(json.loads(line))
                except ValueError:
                    continue
    rows.sort(key=lambda r: r["ts"])
    return rows[-n:]


def check_host(rows, hs, now, stall_min, high, low, window_min):
    """Update the host's state dict hs; return the lines to print."""
    out = []

    # Long stall: polls since the last successful one.
    first_fail = None
    for r in reversed(rows):
        if r.get("ssh_ok"):
            break
        first_fail = r["ts"]
    if first_fail is None:
        if hs.get("stall"):
            out.append(f"LONG STALL ENDED (ok poll at {dt.datetime.fromisoformat(rows[-1]['ts']).astimezone():{STAMP}})")
        hs["stall"] = False
    else:
        mins = (now - dt.datetime.fromisoformat(first_fail)).total_seconds() / 60
        if mins > stall_min and not hs.get("stall"):
            since = dt.datetime.fromisoformat(first_fail).astimezone()
            out.append(f"LONG STALL: no successful poll for {mins:.0f} min (since {since:{STAMP}})")
            hs["stall"] = True

    # Drop rate over the window.
    cutoff = (now - dt.timedelta(minutes=window_min)).isoformat()
    pts = [(r["ts"], (r.get("bssid") or "").lower(), r["wireless"]["retry"]) for r in rows
           if (r.get("wireless") or {}).get("retry") is not None]
    win = [p for p in pts if p[0] >= cutoff]
    if len(win) >= 2:
        span = (dt.datetime.fromisoformat(win[-1][0]) - dt.datetime.fromisoformat(win[0][0])).total_seconds() / 60
        if span >= 2:
            rate = sum(d for _t, _b, d in counter_deltas(win)) / span
            level = hs.get("level")
            if level is None:
                new = "HIGH" if rate > high else "LOW" if rate < low else "MID"
                out.append(f"drop rate baseline {rate:.0f}/min ({new})")
            elif level != "HIGH" and rate > high:
                new = "HIGH"
            elif level != "LOW" and rate < low:
                new = "LOW"
            else:
                new = level
            if level is not None and new != level:
                out.append(f"DROP RATE {level}->{new}: {rate:.0f}/min over the last {span:.0f} min")
            hs["level"] = new
            hs["rate"] = round(rate, 1)
    return out


def run_once(d, hosts, state_path, now, a):
    try:
        with open(state_path) as f:
            st = json.load(f)
    except (OSError, ValueError):
        st = {}
    lines = []
    for h in hosts:
        rows = recent_rows(d, h)
        if not rows:
            continue
        for line in check_host(rows, st.setdefault(h, {}), now, a.stall_min, a.high, a.low, a.window_min):
            lines.append(f"{now.astimezone():{STAMP}} {h} {line}")
    tmp = state_path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, state_path)
    return lines


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("hosts", nargs="+")
    p.add_argument("--dir", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "field-data"))
    p.add_argument("--state", help="state file (default: <dir>/.watch-state.json)")
    p.add_argument("--stall-min", type=float, default=15)
    p.add_argument("--high", type=float, default=30, help="drops/min that count as HIGH")
    p.add_argument("--low", type=float, default=10, help="drops/min below which it is LOW again")
    p.add_argument("--window-min", type=float, default=5)
    p.add_argument("--every", type=float, help="repeat every SECONDS until stopped")
    a = p.parse_args(argv)
    if not os.path.isdir(a.dir):
        p.error(f"--dir {a.dir}: no such directory")
    if a.low >= a.high:
        p.error("--low must be below --high")
    state = a.state or os.path.join(a.dir, ".watch-state.json")
    while True:
        for line in run_once(a.dir, a.hosts, state, dt.datetime.now(dt.timezone.utc), a):
            print(line, flush=True)
        if not a.every:
            return 0
        time.sleep(a.every)


if __name__ == "__main__":
    sys.exit(main())
