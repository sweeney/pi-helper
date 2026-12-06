#!/usr/bin/env python3
"""Per-AP handshake health for a time window, from raw fieldlog journals.

For A/B testing AP changes: run it over the same length of window before and
after a change.

  apcount.py --from YYYY-MM-DDT08:00 --to YYYY-MM-DDT10:00 [--dir field-data] [--names names.json] [HOST...]

Times are local unless they carry an offset. Counts per BSSID:

  assoc     association attempts ("Trying to associate")
  conn      completed connections
  r15       disconnects with reason 15 (4-way handshake timeout)
  r34       disconnects with reason 34 (poor link: frames not acknowledged)
  other     other disconnect reasons
  m3rtx     msg 3/4 retransmits: "Key negotiation completed" repeated for the
            same BSSID, counted only when a reason=15 disconnect (4-way
            handshake timeout) from that BSSID follows before the next
            association. The AP never got the Pi's msg 4, so the uplink is
            lost and the downlink is fine. Repeats on a link that stays up, or
            that later drops for another reason (periodic PTK rekeys), are not
            counted.
  wrongkey  SSID temporarily disabled with reason WRONG_KEY (per host, not per AP)
  nosecret  NetworkManager failed with no-secrets (per host)

--names maps BSSIDs to AP names: a JSON object {"aa:bb:..": "Hall", ...}.
It holds real BSSIDs and room names, so keep it under the gitignored
field-data/ directory (e.g. field-data/names.json), never elsewhere in the repo.
"""

import argparse
import collections
import datetime as dt
import glob
import json
import os
import re
import sys

ASSOC = re.compile(r"Trying to associate with (\S+)")
CONN = re.compile(r"CTRL-EVENT-CONNECTED - Connection to (\S+)")
DISC = re.compile(r"CTRL-EVENT-DISCONNECTED bssid=(\S+) reason=(\d+)")
KEYNEG = re.compile(r"WPA: Key negotiation completed with (\S+)")
WRONGKEY = re.compile(r"CTRL-EVENT-SSID-TEMP-DISABLED .*reason=WRONG_KEY")
NOSECRETS = re.compile(r"device \(wlan0\): state change: \S+ -> failed \(reason 'no-secrets'")


def parse_time(s):
    t = dt.datetime.fromisoformat(s)
    if t.tzinfo is None:
        t = t.astimezone()  # local
    return t


def entries(d, host, t0, t1):
    out = []
    paths = sorted(glob.glob(os.path.join(d, host, "*", "journal.jsonl")))
    for p in paths:
        with open(p) as f:
            for line in f:
                try:
                    e = json.loads(line)
                    us = int(e["__REALTIME_TIMESTAMP"])
                except (ValueError, KeyError):
                    continue
                t = dt.datetime.fromtimestamp(us / 1e6, dt.timezone.utc)
                if t0 <= t < t1:
                    m = e.get("MESSAGE", "")
                    if isinstance(m, list):
                        m = bytes(m).decode("utf-8", "replace")
                    out.append((us, e.get("__CURSOR", ""), m or ""))
    # The same entry can appear in two captures (e.g. a live day file and an
    # archived boot); keep one copy.
    seen, uniq = set(), []
    for us, cur, m in sorted(out):
        key = cur or (us, m)
        if key in seen:
            continue
        seen.add(key)
        uniq.append(m)
    return uniq


def count(messages):
    per_ap = collections.defaultdict(collections.Counter)
    host = collections.Counter()
    last_keyneg = None  # BSSID of the last "Key negotiation completed"
    pending = collections.Counter()  # repeats not yet followed by a disconnect
    for m in messages:
        if g := ASSOC.search(m):
            per_ap[g.group(1).lower()]["assoc"] += 1
            last_keyneg = None
            pending.clear()  # the link outlived them: rekeys, not lost msg 4s
        elif g := CONN.search(m):
            per_ap[g.group(1).lower()]["conn"] += 1
        elif g := KEYNEG.search(m):
            b = g.group(1).lower()
            if last_keyneg == b:
                pending[b] += 1
            last_keyneg = b
        elif g := DISC.search(m):
            b, r = g.group(1).lower(), g.group(2)
            per_ap[b]["r15" if r == "15" else "r34" if r == "34" else "other"] += 1
            if r == "15" and pending[b]:
                per_ap[b]["m3rtx"] += pending[b]
            last_keyneg = None
            pending.clear()
        elif WRONGKEY.search(m):
            host["wrongkey"] += 1
        elif NOSECRETS.search(m):
            host["nosecret"] += 1
    return per_ap, host


def host_dirs(root):
    """Hosts with collected data: directories under root holding <date>/events.jsonl or snapshots.jsonl."""
    return sorted(d for d in os.listdir(root)
                  if glob.glob(os.path.join(root, d, "*", "events.jsonl"))
                  or glob.glob(os.path.join(root, d, "*", "snapshots.jsonl")))


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--from", dest="t0", required=True)
    p.add_argument("--to", dest="t1", required=True)
    p.add_argument("--dir", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "field-data"))
    p.add_argument("--names", help="JSON file mapping BSSID to AP name")
    p.add_argument("hosts", nargs="*", help="default: every host directory under --dir")
    a = p.parse_args(argv)
    if not os.path.isdir(a.dir):
        p.error(f"--dir {a.dir}: no such directory")
    t0, t1 = parse_time(a.t0), parse_time(a.t1)
    names = {}
    if a.names:
        with open(a.names) as f:
            names = {k.lower(): v for k, v in json.load(f).items()}

    cols = ["assoc", "conn", "r15", "r34", "other", "m3rtx"]
    print(f"window {t0:%Y-%m-%d %H:%M} – {t1:%H:%M} ({(t1 - t0).total_seconds() / 3600:.1f} h)")
    for h in a.hosts or host_dirs(a.dir):
        per_ap, hc = count(entries(a.dir, h, t0, t1))
        print(f"\n{h}: wrongkey={hc['wrongkey']} nosecret={hc['nosecret']}")
        if not per_ap:
            print("  (no association activity)")
            continue
        print("  " + "AP".ljust(28) + "".join(c.rjust(7) for c in cols))
        for b, c in sorted(per_ap.items(), key=lambda kv: -sum(kv[1].values())):
            label = f"{names[b]} ({b[-5:]})" if b in names else b
            print("  " + label.ljust(28) + "".join(str(c[k]).rjust(7) for k in cols))
    return 0


if __name__ == "__main__":
    sys.exit(main())
