#!/usr/bin/env python3
"""Turn a raw fieldlog journal capture into a fixture safe for a public repo.

Keeps only wifi-relevant sources (wpa_supplicant, NetworkManager, pi-helper,
wifi watchdogs, brcmfmac kernel lines) and writes one JSON object per line:

  {"t": <seconds since first kept entry>, "src": "<source>", "msg": "<message>"}

Scrubbed:
  - absolute times (made relative), and dates/times inside messages: Go log
    stamps, NM stamps, ISO dates with "T" or a space, syslog "Jan 01 16:54:38";
  - MAC/BSSID addresses, ':' or '-' separated, mapped in order of appearance
    to 02:00:00:00:00:NN; longer MAC-like strings (DHCP client ids) keep a
    one-octet type prefix and have their trailing MAC mapped the same way;
  - IPv4 addresses, mapped to 192.0.2.N, or 100.64.0.N for CGNAT/Tailscale
    (100.64.0.0/10); IPv6 addresses (link-local EUI-64 included) mapped to
    2001:db8::N;
  - SSIDs and NM connection names passed with --ssid (any case), plus the
    value of every SSID='...' / ssid="..." (escaped or not), all as example.net;
  - host names passed with --host, as the whole FQDN they appear in, and any
    *.ts.net (Tailscale) name;
  - NM connection UUIDs, and the regulatory country (alpha2=XX).

A final self-check refuses the output (exit 1) if anything MAC-, IP- or
date-shaped survives outside the placeholder ranges. Review the output by eye
before committing it all the same: the check cannot know your SSID or names.

Usage:
  scrub.py --ssid MY-SSID --host myhost [--since-msg REGEX] [--until-msg REGEX] IN.jsonl > OUT.jsonl
  scrub.py --rescrub [--ssid ...] [--host ...] FIXTURE.jsonl > OUT.jsonl   # re-apply to a fixture
"""

import argparse
import ipaddress
import json
import re
import sys

KEEP_SOURCES = {"wpa_supplicant", "NetworkManager", "pi-helper"}

HEX = "[0-9A-Fa-f]"
# Two-hex-digit groups, one separator throughout, 6 or more groups, not part
# of a longer hex run (so IPv6 groups and hashes are left to other rules).
MAC = re.compile(rf"(?<!{HEX})(?<!{HEX}[:-]){HEX}{{2}}([:-]){HEX}{{2}}(?:\1{HEX}{{2}}){{4,}}(?![:-]?{HEX})")
IPV4 = re.compile(r"(?<![\d.])(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?![\d.]*\d)")
# Candidates only: each is checked with the ipaddress module.
IPV6 = re.compile(rf"(?<![\w.])(?<!{HEX}:)(?<!::)(?:{HEX}{{0,4}}:){{2,7}}{HEX}{{0,4}}(?![\w:.])")
UUID = re.compile(r"\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b", re.I)
# "[pi-helper] 2026/01/01 16:54:38 " and "[network] 2026/01/01 16:54:38 "
GO_LOG_STAMP = re.compile(r"\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} ")
# NetworkManager "<info>  [1767225600.3447] "
NM_STAMP = re.compile(r"\[\d{9,}\.\d+\] ")
ISO_STAMP = re.compile(r"\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?: ?(?:[+-]\d{2}:?\d{2}|Z|UTC))?")
MONTHS = "Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec"
SYSLOG_STAMP = re.compile(rf"\b(?:{MONTHS}) +\d{{1,2}} \d{{2}}:\d{{2}}:\d{{2}}\b")
BARE_DATE = re.compile(r"\b\d{4}[-/]\d{2}[-/]\d{2}\b")
# SSID='...' (wpa_supplicant) and ssid="..." (wpa_supplicant/NM); the value
# may hold \x escapes and even the quote character, so it ends at a quote
# followed by a delimiter.
SSID_VALUE = re.compile(r"""(\bssid=)(['"])(.*?)\2(?=[\s)\],]|$)""", re.I)
TS_NET = re.compile(r"(?<![\w.-])(?:[A-Za-z0-9-]+\.)+ts\.net\b", re.I)
REGDOM = re.compile(r"\b(alpha2|country)=[A-Za-z]{2}\b")

NULL_MAC = "00:00:00:00:00:00"
PLACEHOLDER_MAC = re.compile(r"02:00:00:00:00:[0-9a-f]{2}")  # checked with ':' separators
PLACEHOLDER_V4 = [ipaddress.ip_network("192.0.2.0/24"), ipaddress.ip_network("100.64.0.0/24")]
KEPT_V4 = {"0.0.0.0", "127.0.0.1", "255.255.255.255"}
PLACEHOLDER_V6 = ipaddress.ip_network("2001:db8::/32")


def _v6(candidate):
    """An IPv6 address, or None. MAC-shaped strings (all groups two hex
    digits, e.g. an 8-octet client id) are left to the MAC rule."""
    if re.fullmatch(rf"{HEX}{{2}}(?::{HEX}{{2}})+", candidate):
        return None
    try:
        return ipaddress.IPv6Address(candidate)
    except ValueError:
        return None


class Scrubber:
    def __init__(self, ssids, hosts):
        self.macs, self.ips, self.ip6s = {}, {}, {}
        self.n_lan = self.n_cgnat = 0
        # Names are matched as whole tokens: not inside a longer alphanumeric
        # run, so "home" spares "/homes" and a short host like "pi" spares
        # "[pi-helper]"'s neighbours. Hyphenated neighbours are kept as they
        # are; only the name itself is replaced.
        def token(name):
            return rf"(?<![A-Za-z0-9]){re.escape(name)}(?![A-Za-z0-9])"
        self.ssids = [re.compile(token(s), re.I) for s in sorted(ssids, key=len, reverse=True)]
        # A host name also takes the domain after it when that has two or more
        # labels (host.tailnet.ts.net, host.home.example.org), so the domain
        # can't leak; a single suffix (.service, .local) is kept.
        label = "[A-Za-z0-9-]+"
        self.hosts = [re.compile(rf"{token(h)}(?:(?:\.{label}){{2,}}(?![\w-]))?", re.I)
                      for h in sorted(hosts, key=len, reverse=True)]

    def mac(self, m):
        octets = re.split("[:-]", m.group(0).lower())
        sep = m.group(1)
        prefix, tail = octets[:-6], ":".join(octets[-6:])
        if tail == NULL_MAC:
            mapped = tail
        else:
            if tail not in self.macs:
                if len(self.macs) >= 255:
                    raise ValueError("more than 255 distinct MACs: placeholders exhausted")
                self.macs[tail] = "02:00:00:00:00:%02x" % (len(self.macs) + 1)
            mapped = self.macs[tail]
        # A one-octet prefix (a DHCP client-id's hardware type) says nothing;
        # anything longer could, so it is zeroed.
        if len(prefix) > 1:
            prefix = ["00"] * len(prefix)
        return sep.join(prefix + mapped.split(":"))

    def ip(self, m):
        v = m.group(0)
        octets = [int(x) for x in m.groups()]
        if any(o > 255 for o in octets) or v in KEPT_V4:
            return v
        if v not in self.ips:
            cgnat = octets[0] == 100 and 64 <= octets[1] <= 127
            if cgnat:
                self.n_cgnat += 1
                n, net = self.n_cgnat, "100.64.0"
            else:
                self.n_lan += 1
                n, net = self.n_lan, "192.0.2"
            if n > 254:
                raise ValueError(f"more than 254 distinct addresses for {net}.0/24: placeholders exhausted")
            self.ips[v] = f"{net}.{n}"
        return self.ips[v]

    def ip6(self, m):
        a = _v6(m.group(0))
        if a is None or a.is_unspecified or a.is_loopback:
            return m.group(0)
        if a not in self.ip6s:
            if len(self.ip6s) >= 0xffff:
                raise ValueError("too many distinct IPv6 addresses")
            self.ip6s[a] = "2001:db8::%x" % (len(self.ip6s) + 1)
        return self.ip6s[a]

    def text(self, s):
        s = GO_LOG_STAMP.sub("", s)
        s = NM_STAMP.sub("", s)
        s = ISO_STAMP.sub("<time>", s)
        s = SYSLOG_STAMP.sub("<time>", s)
        s = BARE_DATE.sub("<date>", s)
        s = UUID.sub("00000000-0000-0000-0000-000000000000", s)
        s = MAC.sub(self.mac, s)
        s = IPV6.sub(self.ip6, s)
        s = IPV4.sub(self.ip, s)
        s = SSID_VALUE.sub(lambda m: f"{m.group(1)}{m.group(2)}example.net{m.group(2)}", s)
        for rx in self.ssids:
            s = rx.sub("example.net", s)
        for rx in self.hosts:
            s = rx.sub("pi", s)
        s = TS_NET.sub("host.tailnet.example", s)
        s = REGDOM.sub(lambda m: f"{m.group(1)}=XX", s)
        return s


# ---------------------------------------------------------------------------
# Self-check: deliberately looser than the rules above, so a form they miss
# is caught here rather than published.
# ---------------------------------------------------------------------------

CHECK_MAC = re.compile(rf"{HEX}{{2}}(?:[:-]{HEX}{{2}}){{5,}}")
CHECK_V4 = IPV4
CHECK_V6 = IPV6
CHECK_DATE = [re.compile(r"(?<!\d)\d{4}[-/.]\d{2}[-/.]\d{2}(?!\d)"), SYSLOG_STAMP,
              re.compile(r"\[\d{9,}\.\d+\]")]


def leaks(msg):
    """Identifier-shaped substrings of msg outside the placeholder ranges."""
    found = []
    for m in CHECK_MAC.finditer(msg):
        octets = re.split("[:-]", m.group(0).lower())
        tail, prefix = ":".join(octets[-6:]), octets[:-6]
        if not (tail == NULL_MAC or PLACEHOLDER_MAC.fullmatch(tail)) or (len(prefix) > 1 and set(prefix) != {"00"}):
            found.append(("MAC", m.group(0)))
    for m in CHECK_V4.finditer(msg):
        if any(int(o) > 255 for o in m.groups()) or m.group(0) in KEPT_V4:
            continue
        if not any(ipaddress.ip_address(m.group(0)) in n for n in PLACEHOLDER_V4):
            found.append(("IPv4", m.group(0)))
    for m in CHECK_V6.finditer(msg):
        a = _v6(m.group(0))
        if a and not (a.is_unspecified or a.is_loopback or a in PLACEHOLDER_V6):
            found.append(("IPv6", m.group(0)))
    for rx in CHECK_DATE:
        found += [("date", m.group(0)) for m in rx.finditer(msg)]
    return found


class LeakError(Exception):
    pass


def self_check(rows):
    bad = [(i + 1, kind, v) for i, r in enumerate(rows) for kind, v in leaks(r["msg"])]
    if bad:
        detail = "; ".join(f"row {i}: {kind} {v!r}" for i, kind, v in bad[:10])
        more = f" (and {len(bad) - 10} more)" if len(bad) > 10 else ""
        raise LeakError(f"{len(bad)} identifier(s) survived scrubbing: {detail}{more}")
    return rows


def source_of(e):
    unit = e.get("_SYSTEMD_UNIT") or ""
    if unit.startswith("wifi-watchdog"):
        return "watchdog"
    ident = e.get("SYSLOG_IDENTIFIER") or e.get("_COMM") or ""
    if ident in KEEP_SOURCES:
        return ident
    if ident == "kernel" and "brcmf" in str(e.get("MESSAGE", "")):
        return "kernel"
    return None


def message(e):
    m = e.get("MESSAGE", "")
    if isinstance(m, list):
        m = bytes(m).decode("utf-8", "replace")
    return m or ""


def scrub(lines, ssids, hosts, since=None, until=None):
    sc = Scrubber(ssids, hosts)
    out, t0, started = [], None, since is None
    for line in lines:
        line = line.strip()
        if not line:
            continue
        e = json.loads(line)
        src = source_of(e)
        if src is None:
            continue
        msg = message(e)
        if not started:
            if not re.search(since, msg):
                continue
            started = True
        us = int(e.get("__REALTIME_TIMESTAMP", "0"))
        if t0 is None:
            t0 = us
        out.append({"t": round((us - t0) / 1e6, 3), "src": src, "msg": sc.text(msg)})
        if until and re.search(until, msg):
            break
    return out


def rescrub(lines, ssids=(), hosts=()):
    """Apply the current rules again to an existing fixture ({"t","src","msg"} rows)."""
    sc = Scrubber(ssids, hosts)
    out = []
    for line in lines:
        if line.strip():
            r = json.loads(line)
            out.append({**r, "msg": sc.text(r["msg"])})
    return out


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("input")
    p.add_argument("--ssid", action="append", default=[], help="SSID or connection-name fragment to replace (repeatable)")
    p.add_argument("--host", action="append", default=[], help="host name to replace (repeatable)")
    p.add_argument("--since-msg", help="start at the first kept message matching this regex")
    p.add_argument("--until-msg", help="stop after the first kept message matching this regex")
    p.add_argument("--rescrub", action="store_true", help="input is an existing fixture: re-apply the rules to its messages")
    a = p.parse_args(argv)
    try:
        with open(a.input, encoding="utf-8") as f:
            if a.rescrub:
                rows = rescrub(f, a.ssid, a.host)
            else:
                rows = scrub(f, a.ssid, a.host, a.since_msg, a.until_msg)
        self_check(rows)
    except (LeakError, ValueError) as e:
        print(f"scrub.py: {e}; nothing written", file=sys.stderr)
        return 1
    for r in rows:
        sys.stdout.write(json.dumps(r, ensure_ascii=False) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
