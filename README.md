# pi-helper

A lightweight Go daemon for Raspberry Pi that monitors system state and exposes simplified environment variables via `/run/pi-helper.env` for other systemd services to consume.

## Why pi-helper?

When running headless Raspberry Pi projects, other services often need to know about system state—particularly network connectivity. Rather than having each service implement its own monitoring logic, pi-helper provides a single source of truth that services can consume via a simple environment file.

**Use cases:**
- LED status indicators that show network state
- Services that need to wait for network connectivity
- Display scripts showing connection info
- Any systemd service that needs to react to network changes

**Design principles:**
- **Simple**: One daemon, one env file, standard systemd integration
- **Efficient**: Event-driven with netlink, minimal polling as backup
- **Portable**: Runs on Pi Zero (ARMv6) through Pi 5
- **Testable**: Interface-based design with comprehensive tests

See [PLAN.md](PLAN.md) for the full implementation plan and architecture details.

## Environment Variables

pi-helper writes the following variables to `/run/pi-helper.env`:

| Variable | Values | Description |
|----------|--------|-------------|
| `NETWORK_STATUS` | `connected`, `disconnected`, `connecting` | Overall network connectivity |
| `NETWORK_TYPE` | `wifi`, `ethernet`, `` | Primary connection type |
| `NETWORK_IP` | e.g., `192.168.1.100` | IP address of primary interface |
| `NETWORK_GATEWAY` | e.g., `192.168.1.1` | Default gateway |
| `NETWORK_WIFI_STATUS` | `connected`, `disconnected`, `no-hardware` | Wifi-specific status |
| `NETWORK_WIFI_SSID` | e.g., `MyNetwork` | Connected wifi network name (from `iw dev <if> link`, unescaped to the raw bytes, falling back to `iwgetid`; each lookup is cut off after 2s, and a failure is logged once) |
| `NETWORK_WIFI_BSSID` | e.g., `02:00:00:00:00:01` | The access point the Pi is associated with, lower case (from `iw dev <if> link`; empty when not associated, or when only `iwgetid` works). Changes on a roam |
| `NETWORK_HOST` | e.g., `raspberrypi` | System hostname (empty if unset or unreadable) |

Every variable is always present; a value that cannot be determined is written
as an empty string rather than omitted, so consumers can rely on the key
existing. `NETWORK_HOST` is whatever the system reports (short name on a
default Pi install, FQDN if one is configured); it is re-read on every poll, so
a hostname change is picked up without restarting the daemon.

## Installation

### Prerequisites

- Raspberry Pi running Raspberry Pi OS (or similar Linux)
- Go 1.21+ on your build machine
- On the Pi, for the WiFi resilience features, `NETWORK_WIFI_SSID` and `NETWORK_WIFI_BSSID`: `iw` and `nmcli` (`sudo apt-get install -y iw network-manager`). These are optional — the daemon runs without them and just skips the WiFi tuning, logging once that it can't read the SSID. `iwgetid` (`wireless-tools`) is an optional fallback for the SSID, but gives no BSSID, so without `iw` recovery is never aimed at an access point. `wpa_cli` is not used: under the unit's `PrivateTmp=true` its replies never arrive (see issue #9).

### First-Time Setup

`setup.sh` is a one-time host bootstrap: it creates `/opt/pi-helper/bin`, installs the systemd unit, configures a `NOPASSWD` sudoers entry for managing the service, and enables it on boot. It also warns if `iw`/`nmcli` are missing.

1. Copy the setup files to your Pi:
   ```bash
   ssh pi@raspberrypi.local 'mkdir -p ~/pi-helper-setup'
   scp setup.sh pi-helper.service pi@raspberrypi.local:~/pi-helper-setup/
   ```

2. Run setup on the Pi:
   ```bash
   ssh pi@raspberrypi.local 'cd ~/pi-helper-setup && sudo ./setup.sh'
   ```

3. Deploy the binary (see below). The setup files are no longer needed afterward.

### Deploying

After setup, deploy (and update) with a single command from the repo:

```bash
make deploy HOST=pi@raspberrypi.local
```

`deploy/deploy.sh` does everything:

- **Detects the target architecture** over SSH (`uname -m`) and builds the matching binary — `arm64`, `armv7`, `armv6`, or `amd64`. No need to pick a build target by hand.
- Uploads a timestamp-versioned binary to `/opt/pi-helper/bin/pi-helper-<version>` and atomically swaps the `pi-helper` symlink to point at it.
- **Survives a bad link.** A Pi whose wifi is struggling can answer pings and small SSH commands while bulk transfers stall. The upload uses `rsync --partial --append`, retried up to 30 times, so each try resumes where the last stopped. It lands in a hidden `.part` file and becomes a version only once its SHA-256 matches the local build. Every SSH command has connect and keepalive timeouts and is retried if the connection fails. The Pi needs `rsync` installed.
- Restarts the service and **verifies** the deploy: the service is active, the running binary reports the version just built, and `/run/pi-helper.env` has been written *by the new process*. `/run` is tmpfs and survives a service restart, so the env file is deleted before the restart — otherwise the previous process's file would satisfy the check and a daemon that never wrote anything would look healthy. The check then waits up to 30s for the file to reappear (on a Pi, wifi can take ~10s to associate) and prints its contents.
- Prunes old versioned binaries, keeping the most recent 3 (so rollback is just re-pointing the symlink).

Verify manually any time with:

```bash
ssh pi@raspberrypi.local 'systemctl status pi-helper && cat /run/pi-helper.env'

# Confirm NETWORK_HOST agrees with the host itself
ssh pi@raspberrypi.local 'hostname; grep NETWORK_HOST /run/pi-helper.env'
```

## Building from Source

### Requirements

- Go 1.21 or later
- Make (optional, for convenience)

### Build Commands

```bash
# Build for current platform
make build

# Build for Pi Zero (ARMv6)
make build-pi-zero

# Build for Pi Zero 2 and newer, 32-bit OS (ARMv7)
make build-pi-zero2

# Build for 64-bit Pi OS (Pi 3/4/5, arm64)
make build-arm64

# Build all variants
make build-all

# Run tests
make test

# Clean build artifacts
make clean
```

### Manual Build

```bash
# For Pi Zero (ARMv6)
GOOS=linux GOARCH=arm GOARM=6 go build -o pi-helper ./cmd/pi-helper

# For Pi Zero 2, Pi 2/3/4/5 on a 32-bit OS (ARMv7)
GOOS=linux GOARCH=arm GOARM=7 go build -o pi-helper ./cmd/pi-helper

# For Pi 3/4/5 on a 64-bit OS (arm64)
GOOS=linux GOARCH=arm64 go build -o pi-helper ./cmd/pi-helper
```

For deploys, prefer `make deploy HOST=…`, which picks the right target automatically by inspecting the remote host.

## Usage

### Command Line

```
pi-helper [flags]

Flags:
  --env-file string            Path to env file (default "/run/pi-helper.env")
  --poll-interval duration     Polling interval (default 30s)
  --wifi-recovery-delay duration
                               Grace period before nudging a dropped WiFi
                               connection back up; 0 disables (default 60s)
  --wifi-recovery-max-delay duration
                               Longest wait between repeated recovery attempts
                               while WiFi stays down (default 10m)
  --wifi-recovery-timeout duration
                               Deadline for a single recovery attempt
                               (default 2m)
  --wifi-recovery-min-delay duration
                               Least wait after a drop before an attempt,
                               resumed cycles included, unless NetworkManager
                               has given up with no-secrets (default 15s)
  --wifi-recovery-no-secrets-retry duration
                               Wait after an attempt that failed for want of
                               secrets, instead of doubling; 0 doubles as for
                               other failures (default 15s)
  --wifi-recovery-check-journal
                               On a drop, read NetworkManager's journal to
                               skip the wait if it has given up with
                               no-secrets; =false turns it off (default true)
  --verbose                    Enable verbose logging
  --version                    Print version and exit
```

### Consuming from Other Services

Other systemd services can consume the environment file:

```ini
[Unit]
Description=My Service
After=pi-helper.service
Wants=pi-helper.service

[Service]
Type=simple
EnvironmentFile=-/run/pi-helper.env
ExecStart=/usr/local/bin/my-service
```

The `-` prefix on `EnvironmentFile` makes it optional (service starts even if file doesn't exist yet).

### Example: Shell Script

```bash
#!/bin/bash
source /run/pi-helper.env

if [ "$NETWORK_STATUS" = "connected" ]; then
    echo "$NETWORK_HOST connected via $NETWORK_TYPE at $NETWORK_IP"
else
    echo "$NETWORK_HOST network disconnected"
fi
```

### Example: Python

```python
import os

def load_pi_helper_env():
    env = {}
    try:
        with open('/run/pi-helper.env') as f:
            for line in f:
                if '=' in line:
                    key, value = line.strip().split('=', 1)
                    env[key] = value
    except FileNotFoundError:
        pass
    return env

env = load_pi_helper_env()
if env.get('NETWORK_STATUS') == 'connected':
    print(f"{env.get('NETWORK_HOST')} connected: {env.get('NETWORK_IP')}")
```

## Development

### Project Structure

```
pi-helper/
├── cmd/pi-helper/           # CLI entry point
├── internal/
│   ├── daemon/              # Main daemon loop
│   ├── envwriter/           # Atomic file writing
│   ├── network/             # Network monitoring (netlink + polling)
│   └── wifi/                # WiFi power save + NetworkManager tuning
├── deploy/                  # deploy.sh, field-test scripts and their tests
├── tools/fieldlog/          # Field diagnostics: collector, summaries, scrubber
├── testdata/field/          # Scrubbed real-world wifi journals (fixtures)
├── Makefile
├── setup.sh                 # Pi setup script
├── pi-helper.service        # Systemd unit file
└── .github/workflows/       # CI configuration
```

### Running Tests

```bash
make test               # Everything: Go, the field tools and the deploy scripts
go test ./...           # Go only
go test -race ./...     # With race detector
python3 -m unittest discover -s tools/fieldlog    # Field tools
for t in deploy/test-*.sh; do bash "$t"; done     # Deploy scripts, incl. deploy.sh, against stubs (no Pi needed)
```

### How It Works

1. **Netlink Events**: On Linux, pi-helper subscribes to netlink for real-time notifications of network changes (link up/down, address changes, route changes).

2. **Polling Backup**: Every 30 seconds (configurable), pi-helper polls the current state as a fallback in case netlink events are missed.

3. **Atomic Writes**: When state changes, pi-helper writes to a temporary file then atomically renames it to `/run/pi-helper.env`, ensuring readers never see partial writes.

4. **Hostname**: Each poll reads the system hostname (`os.Hostname`) into `NETWORK_HOST`. The value is validated against the RFC 1123 character set before being published, because consumers `source` the env file as shell; anything unexpected (including the kernel's `(none)` placeholder on an unconfigured host) is written as an empty value and logged once.

5. **Interface Detection**: Determines interface type by name pattern (`wlan*` = wifi, `eth*`/`enp*` = ethernet) and finds the primary interface by checking which has the default route. If no interface has one, it falls back to the first running interface with an address — skipping loopback, container plumbing (`docker*`, `veth*`, `br-*`, `virbr*`) and VPN/tunnel devices (`tailscale*`, `wg*`, `tun*`, `tap*`, `zt*`).

   Skipping tunnels matters on a host running Tailscale or WireGuard: `tailscale0` stays up and keeps its address when wifi drops, so without the skip it would be chosen as the primary interface and pi-helper would report `NETWORK_STATUS=connected` on a `100.x` address with no gateway, while the LAN was unreachable. Note that a tunnel's *routes* are already invisible here — Tailscale keeps them in routing table 52, and route enumeration only reads the main table — so it is only this fallback search that needed guarding.

6. **WiFi Resilience**: At startup, pi-helper disables WiFi power save and sets NetworkManager's `autoconnect-retries` to infinite on all wireless connections. While running, it nudges a dropped WiFi connection back up via `nmcli` after a grace period (see below).

## WiFi Resilience

Headless Pis on WiFi drop off the network in ways that are hard to diagnose. pi-helper applies three mitigations. All are runtime-only (nothing is persisted to firmware or config files), and all are idempotent — re-checked and re-applied on every start, so they survive reboots as long as pi-helper is enabled. Each requires an external tool (`iw` or `nmcli`); if a tool is absent the daemon logs it and continues without that mitigation.

The work happens in `applyWifiConfig()`, called once in the daemon's `Run()` loop just after writing the initial network state, plus a recovery timer that runs while the daemon is up.

### 1. Disable WiFi power save

The Linux kernel's WiFi power save mode lets the wireless driver sleep the radio aggressively. On a Pi Zero W (the `brcmfmac` driver) this can silently drop long-lived TCP connections (e.g. an MQTT broker times the client out while the radio sleeps), and the Pi can eventually lose association entirely and become unreachable — with no kernel log warning, since the interface still looks "up".

At startup pi-helper runs `iw dev <iface> set power_save off` on every wireless interface. Wireless interfaces are found via `WirelessInterfaces()`, which reads `/sys/class/net` for a `wireless` subdirectory (authoritative, no external command needed).

### 2. Infinite NetworkManager autoconnect-retries

By default NetworkManager gives up reconnecting a connection after a finite number of `autoconnect-retries`. On a flaky link the Pi can exhaust them and stay offline indefinitely. pi-helper sets `autoconnect-retries` to `0` (infinite) on every `802-11-wireless` connection via `nmcli`, so NetworkManager keeps trying forever.

### 3. Active recovery nudge

While running, pi-helper watches connectivity. When WiFi drops, it waits a grace period (`--wifi-recovery-delay`, default 60s; set to `0` to disable) and, if still down, runs `nmcli connection up` to nudge the connection back. If WiFi recovers on its own first, the pending recovery is put on hold, and dropped for good once the link has stayed up for 30s.

**No wait when NetworkManager has already given up.** As soon as it sees a drop, pi-helper reads NetworkManager's journal (`journalctl -u NetworkManager`, the last 2 minutes) for the WiFi device. If its last activation failed with `no-secrets` and none has started since, NetworkManager has blocked autoconnect and will do nothing more, so the first attempt is made then instead of after the grace period. In the field, about 35 such drops in a day each lasted 59–83 s, of which 60 s was the wait; the attempt itself took 4–15 s. pi-helper may see the drop before NetworkManager has failed the activation (in the field it failed 0.32 s after the disconnect, by way of `need-auth`), so a check that finds NetworkManager still trying is made again 2s after the drop and once more at the minimum delay (below): a `no-secrets` drop then waits about 2s, at most the minimum delay, not the full grace period. The journal is read because the device state can't tell: NetworkManager moves the device from `failed` to `disconnected`, with reason `none`, within a fraction of a second, so a later look at the device sees only `disconnected`. If the journal can't be read, the drop is treated as one NetworkManager is still handling, with no re-check (see issue #12). `--wifi-recovery-check-journal=false` turns the check off: every drop then waits the usual delay.

**Never sooner than 15s after any other drop.** While NetworkManager is still handling a drop itself, no attempt is made sooner than `--wifi-recovery-min-delay` (default 15s) after it, whether the cycle is new or resumed (below). An attempt at once raced wpa_supplicant's own reconnection: NetworkManager replaced that activation, the handshake then failed, and the outage was partly pi-helper's doing. The minimum never exceeds `--wifi-recovery-delay`, so a shorter delay is kept as set.

**A reconnection has to last before it counts.** While NetworkManager has given up on the connection, the link can read as connected for a moment during association attempts. So a reconnection only ends the recovery cycle once it has lasted 30s. If WiFi drops again sooner, the cycle resumes where it was: the same count of failed attempts, and the next attempt when it was due, or after the usual backoff for the failed attempts if that is sooner, but in either case no sooner than the minimum delay after the drop (sooner only if NetworkManager has given up with `no-secrets`). An attempt that succeeded, or was still running, doesn't count towards the backoff, so a drop just after a successful recovery waits the first delay again. Before this, each flicker restarted the countdown and pushed the first attempt back (see issue #7). The 30s window is fixed, not a flag. With `--wifi-recovery-delay` shorter than 30s, the attempt that was due may already have passed when the cycle resumes, so it runs after the minimum delay.

**Recovery keeps trying until WiFi is back.** After each attempt, pi-helper schedules another one, doubling the wait each time (60s, 2m, 4m, 8m, then every `--wifi-recovery-max-delay`, default 10m), until WiFi has stayed connected for 30s. Each wait is counted from the end of the previous attempt, and an attempt can itself take up to `--wifi-recovery-timeout` (default 2m), so the real spacing is somewhat longer than that schedule. After a successful attempt it re-reads the monitor's live state: if WiFi is up, the cycle ends there and the env file is updated at once. If the monitor hasn't seen the link yet, a follow-up attempt stays armed as a safety net (logged as waiting for the link, not as still disconnected), because `connection up` returning 0 does not mean the link stayed up.

**A failed handshake is retried soon, without doubling.** When an attempt fails because NetworkManager wanted secrets (`nmcli` exits with status 4 and says "Passwords or encryption keys are required", or gives the `no-secrets` reason "Secrets were required, but not provided"), the next attempt comes after `--wifi-recovery-no-secrets-retry` (default 15s, which also clears wpa_supplicant's 10s block on an SSID after `WRONG_KEY`), and the backoff isn't doubled. Exit status 4 alone isn't enough: `nmcli` uses it for any failed activation. An attempt counts as one of these if any of its tries (one per access point or connection tried) failed on secrets, not only if all did; the cap below bounds the cost. The network answered, so another try soon may land on a working AP; in the field, outages of 7–8 minutes were three attempts on an AP whose handshake was failing, 2 and then 4 minutes apart, and the third worked at once. Other failures (no network found, timeouts) still double the wait, from where it was: the handshake failures don't count towards it. After five such retries in one cycle, they back off like any other failure, so a password that really is wrong doesn't mean an attempt every few seconds for ever.

Each attempt runs off the main loop, so state keeps being written while `nmcli` works. Within an attempt, each `connection up` gets an equal share of the remaining `--wifi-recovery-timeout`, and `nmcli --wait` is set from that share (at most 45s), so a slow first candidate cannot starve the rest. Each saved network gets one; when recovery is aimed at an access point (below), the aimed try takes one more, so with the default 2m and three saved networks each `nmcli --wait` is about 28s rather than about 38s. Waiting for an address (below) can run past a share, up to the whole timeout. Before each attempt the daemon:

- re-reads the monitor's live state, and skips the attempt if WiFi is already up: re-activating a working connection would drop it;
- asks NetworkManager whether it is itself still activating WiFi (device states 40–90, e.g. on a slow boot or DHCP), and if so defers rather than restarting that activation. This is capped at two deferrals in a row. The `need-auth` state (60) is never deferred: on these Pis it is how a handshake timeout leads into the `no-secrets` failure that recovery exists to break.

If NetworkManager has no saved WiFi connections at all, there is nothing to bring up: recovery logs it once and stops until WiFi state changes, rather than retrying for ever. A negative delay, minimum delay or no-secrets retry, or a zero or negative max delay or timeout, is rejected at startup (a delay of 0 disables recovery).

Recovery is also armed when the daemon starts, or WiFi hardware appears, while the host has no network at all, since no connected→disconnected transition will ever arrive in that case. That kind of recovery is called off as soon as any link (e.g. ethernet) comes up: a host on ethernet with idle WiFi is left alone. WiFi that was in use and dropped keeps being retried even if ethernet is up.

This matters because NetworkManager can stop retrying on its own despite `autoconnect-retries 0`. On a marginal link, a 4-way-handshake timeout is reported by wpa_supplicant as `WRONG_KEY`. NM then fails the activation with `no-secrets`, which blocks autoconnect for that connection until it is activated explicitly. Earlier versions made a single attempt; if it failed, the Pi stayed offline until power-cycled (see issue #1).

**Which connection gets brought up** is derived from NetworkManager, never hardcoded. Recovery only runs while WiFi is down, so the *active* connection cannot be consulted at that moment — instead pi-helper lists NetworkManager's saved `802-11-wireless` connections, which are visible regardless of link state, and tries them in turn until one comes up.

On a Pi with several saved networks, the connection carrying the SSID the daemon was last associated with is tried first, then the rest. The match is made on each connection's `802-11-wireless.ssid` field rather than its name, because the two often differ — netplan names a connection `netplan-wlan0-example.net` for SSID `example.net`. If no SSID matches (or the SSID cannot be read), the saved order is used as-is.

**Recovery aims at the last access point that worked.** pi-helper follows which access point (BSSID) the Pi is on. Once it has stayed on one for 2 minutes, that AP counts as known to work, and a brief stay on another (a roam that drops it within seconds, or an association whose handshake fails) doesn't replace it. Each attempt first brings the preferred connection up on that AP only (`nmcli connection up id <name> ap <bssid>`), then, if that fails, the usual way, letting NetworkManager pick any AP. Aiming applies to that one activation: the saved connection is not changed, so the Pi still roams normally afterwards. This is for Pis that can hear an AP which looks stronger but can't hold them. In the field, a Pi roamed off its working AP onto ones that failed the 4-way handshake (`reason=15`) or dropped it within 34 s (`reason=34`), and a plain `connection up` lets wpa_supplicant make the same choice again. Requires `iw` (for the BSSID); without it, recovery works as before.

The known-good AP is held in memory only: it is lost when pi-helper restarts (the AP the Pi is on at start counts, timed from the start), and it is replaced only by another stay of 2 minutes. It is not dropped when aimed tries at it fail; each such attempt costs one share of the timeout before the plain try. Roams are seen at the monitor's poll interval (default 30s), since pi-helper's netlink subscription (rtnetlink link, address and route events) doesn't see them, so a stay is timed from the first poll that sees it, and one shorter than a poll may not be seen at all.

**An activation that is getting its address is not thrown away.** When `nmcli` gives up waiting, NetworkManager carries on activating, and starting the next candidate would replace that activation. So if NetworkManager is past association and getting an address (device states 70, 80 and 90: `ip-config`, `ip-check` and `secondaries`), the attempt waits for it, within `--wifi-recovery-timeout`, instead of moving on. Over a lossy link DHCP alone can take most of a minute: in the field, a Pi stayed associated for 45 s without getting an address, until NetworkManager gave up on the activation.

### Verifying on the device

```bash
# What the daemon applied at last start
journalctl -u pi-helper --no-pager | grep wifi
# Expected (first run):  wifi: wlan0: power save disabled
#                        wifi: <conn>: autoconnect-retries set to infinite
# Expected (later runs): wifi: wlan0: power save already off
#                        wifi: <conn>: autoconnect-retries already infinite

# Confirm power save is currently off
sudo iw dev wlan0 get power_save
# Expected: Power save: off

# Confirm autoconnect-retries is infinite (0)
nmcli -t -f connection.autoconnect-retries connection show <connection-name>
# Expected: connection.autoconnect-retries:0

# The access point the Pi is on (empty without iw)
grep BSSID /run/pi-helper.env
# Expected: NETWORK_WIFI_BSSID=<bssid>

# Aimed recovery
journalctl -u pi-helper --no-pager | grep -E 'access point|bssid'
# Expected: wifi: left access point <bssid> after <stay>; recovery will aim there first
#           wifi: trying "<conn>" on the last access point that worked, <bssid>
#           network: state changed: bssid: <old> → <new>   (a roam)

# Recovery timing
journalctl -u pi-helper --no-pager | grep -E 'given up|wanted secrets'
# Expected: wifi: NetworkManager has given up (no-secrets), not waiting
#           wifi: NetworkManager wanted secrets (a failed handshake), next recovery attempt in 15s
```

Note: this setting is applied at runtime, not persisted in firmware. It is re-applied every time pi-helper starts, so it survives reboots as long as pi-helper is enabled as a systemd service.

## Field-Test Tools

Tools used to diagnose wifi failures on deployed Pis. None of them is needed to run pi-helper.

- **`tools/fieldlog/`**: collects wifi journals and link snapshots from Pis over SSH, and summarises them. The snapshots include the radio's retry-drop counter, TCP retransmits, and stall probes when pings answer but SSH doesn't. `scrub.py` turns a real journal into a fixture safe to commit. See [`tools/fieldlog/README.md`](tools/fieldlog/README.md) for requirements, usage and the scrub-then-review workflow. Raw data goes in the gitignored `field-data/`.
- **`deploy/enable-persistent-journal.sh [--check] [--yes] user@host`**: makes the Pi's journal survive reboots, so the logs explaining an outage aren't lost when the Pi is power-cycled to end it.
- **`deploy/wifi-pin-ap.sh [--check] [--yes] [--minutes N] user@host BSSID`** (and `--undo user@host`): temporarily locks a Pi to one AP for an A/B test, using an in-memory BSSID lock with a revert timer and a disconnect guard. Limits:
  - Don't deploy pi-helper or modify the wifi profile while a lock is active. A plain `nmcli connection modify` writes the in-memory lock to disk.
  - The guard ends a lock if the Pi drops off the AP. It can't detect an AP that keeps the Pi associated but unusable; the revert timer ends that case.
- **`deploy/disable-bluetooth.sh [--check] [--yes] [--undo] user@host`**: turns Bluetooth off (stops and disables its services and soft-blocks the radio) without a reboot or a `config.txt` edit. On a Pi Zero W, Wi-Fi and Bluetooth share one radio.

These deploy scripts need an interactive terminal for `sudo` on the Pi.

## Project Statistics

The first version was written entirely by Claude (Opus 4.5) in a single session. These figures are for that version; current line counts are in the file breakdown below.

| Metric | Value |
|--------|-------|
| **Source code** | 1,094 lines |
| **Test code** | 1,089 lines |
| **Config/scripts** | 404 lines |
| **Total Go code** | 2,183 lines |
| **Test coverage** | Unit tests for all packages |
| **Time to implement** | ~45 minutes |
| **Estimated cost** | ~$15 |

### File Breakdown

| File | Lines | Purpose |
|------|-------|---------|
| `daemon/daemon_test.go` | 1718 | Daemon + wifi recovery tests |
| `daemon/daemon.go` | 1291 | Main daemon loop, wifi recovery |
| `network/monitor_test.go` | 845 | Monitor tests |
| `network/monitor.go` | 621 | Network state monitoring |
| `daemon/recovery_timing_test.go` | 515 | Recovery timing: no-secrets at once (re-checked if NM hasn't failed yet), minimum delay, short retry after a failed handshake |
| `daemon/recovery_settle_test.go` | 381 | Recovery: reconnect flickers, backoff after success, stale updates |
| `daemon/aimed_recovery_test.go` | 368 | Recovery: aiming at the last good AP, waiting for an address |
| `wifi/nmconnections_test.go` | 278 | NetworkManager wrapper tests |
| `daemon/replay_test.go` | 228 | Replays a real outage; fixture leak guard |
| `daemon/recovery_edges_test.go` | 224 | Recovery: stale results, no-hardware gaps, live state |
| `daemon/recovery_cycle_test.go` | 218 | Recovery cycle edge cases |
| `wifi/nmconnections.go` | 324 | NetworkManager (nmcli) wrappers; reads NM's journal for no-secrets |
| `envwriter/writer_test.go` | 202 | Env writer tests |
| `network/ssid_test.go` | 334 | SSID and BSSID lookup, timeout, warning; roams as updates |
| `daemon/run_loop_test.go` | 186 | Drives Run's recovery loop with a fake network |
| `network/state_test.go` | 177 | State type tests |
| `network/netlink_linux.go` | 150 | Linux netlink implementation |
| `network/netlink.go` | 111 | Netlink types + interface classification |
| `envwriter/writer.go` | 94 | Atomic file writing |
| `network/netlink_test.go` | 92 | Netlink helper tests |
| `network/state.go` | 85 | Network state types |
| `wifi/nosecrets_test.go` | 110 | Telling no-secrets failures from nmcli and NM's journal |
| `wifi/connectionup_test.go` | 71 | nmcli wait and device-state tests |
| `wifi/powersave.go` | 54 | WiFi power save control (iw) |
| `main.go` | 60 | CLI entry point |
| `wifi/powersave_test.go` | 42 | Power save tests |
| `network/netlink_stub.go` | 38 | Stub for non-Linux (build tag) |

Totals: **2779 lines of source, 5908 of tests** (Go only).

## License

MIT

## Contributing

Contributions welcome! Please ensure tests pass (`make test`) before submitting PRs.
