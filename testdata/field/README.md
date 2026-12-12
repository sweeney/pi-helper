# Field fixtures

Real wifi journals from deployed Pis, scrubbed by `tools/fieldlog/scrub.py`:
relative times, MACs as 02:00:00:00:00:NN, IPs in 192.0.2.0/24 (LAN) and
100.64.0.0/24 (Tailscale), IPv6 in 2001:db8::/32, SSID as example.net,
regulatory country as alpha2=XX, no host names or dates. See
`tools/fieldlog/README.md` for how to make a new one.

| File | What it shows |
|---|---|
| `../../internal/daemon/testdata/stranded-after-failed-recovery.jsonl` (kept beside the Go test that replays it) | Pi Zero W roaming between near-equal APs. Handshake timeouts (reason 15) are logged as WRONG_KEY, NM goes need-auth → failed (no-secrets), pi-helper recovers it three times, then its single attempt fails and nothing retries. |
| `uplink-loss-msg4-roam-back.jsonl` | A roam to an AP the Pi can hear but not reach: the Pi completes the 4-way handshake, the AP re-sends msg 3 every second (the Pi logs "Key negotiation completed" each time) because msg 4 never arrives, then reason 15. The Pi's side had completed, so there's no WRONG_KEY; it connects to a second AP (`…:02`) about 0.4 s later. |

Each line: `{"t": seconds, "src": "wpa_supplicant|NetworkManager|pi-helper|watchdog|kernel", "msg": "..."}`.
