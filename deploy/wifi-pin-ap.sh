#!/usr/bin/env bash
# Temporarily lock a Pi's wifi to one access point (BSSID), for an A/B test,
# with an automatic revert and a disconnect guard.
#
# The lock is NetworkManager's 802-11-wireless.bssid, set with
# `nmcli connection modify --temporary`: it lives only in NetworkManager's
# memory and is gone after a NetworkManager restart or reboot. (`nmcli
# connection up <profile> ap <BSSID>` is only a hint on NetworkManager 1.52;
# wpa_supplicant still picks the strongest AP, so it can't be used for this.)
# The profile is addressed by UUID, never by name.
#
# While a lock is active, don't deploy or restart pi-helper and don't modify
# the wifi profile in any other way. Any `nmcli connection modify` WITHOUT
# --temporary makes NetworkManager save the whole in-memory profile, lock
# included, to disk, where it survives reboots. pi-helper does exactly that at
# startup when the profile's connection.autoconnect-retries isn't 0, so this
# script refuses to set a lock unless it already is 0 (run pi-helper once
# first). Ending a lock logs a warning to the journal if the profile's file on
# disk has a bssid= line.
#
# The lock ends by itself:
#   - when the revert timer fires (--minutes, default 60);
#   - when the disconnect guard sees wlan0 down on two checks in a row
#     (checked every minute);
#   - at once if the locked activation fails.
# So a locked AP that drops the Pi can't strand it; one that keeps it
# associated but unusable is ended by the revert timer.
# Ending it clears the lock and re-activates the profile, so NetworkManager
# chooses the AP again. Both timers are armed BEFORE the switch, so a Pi that
# drops off the network during the test still reverts.
#
# Usage:
#   deploy/wifi-pin-ap.sh [--check] [--yes] [--minutes N] user@host BSSID
#   deploy/wifi-pin-ap.sh [--check] [--yes] --undo user@host
#
#   --check     report the current AP, the target's signal and any lock; change nothing
#   --yes       don't prompt before changing the Pi
#   --minutes   how long the lock lasts before the automatic revert (default 60)
#   --undo      end a lock now: stop both timers, clear the lock, re-activate
#
# Changing the AP briefly drops the Pi's wifi (a few seconds), so the SSH
# session may end abruptly; the script then reconnects and checks the result.
# sudo on the Pi asks for your password, so run this from a terminal.

set -euo pipefail

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; }

CHECK=0
YES=0
UNDO=0
MINUTES=60
REMOTE=""
BSSID=""
while [ $# -gt 0 ]; do
  case "$1" in
    --check) CHECK=1 ;;
    --yes) YES=1 ;;
    --undo) UNDO=1 ;;
    --minutes)
      [ $# -ge 2 ] || { echo "--minutes needs a value" >&2; exit 2; }
      MINUTES="$2"; shift ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
    *)
      if [ -z "$REMOTE" ]; then REMOTE="$1"
      elif [ -z "$BSSID" ]; then BSSID="$1"
      else echo "too many arguments" >&2; exit 2; fi ;;
  esac
  shift
done
[ -n "$REMOTE" ] || { usage >&2; exit 2; }
case "$MINUTES" in ''|*[!0-9]*) echo "--minutes must be a whole number" >&2; exit 2 ;; esac
[ "$MINUTES" -ge 1 ] && [ "$MINUTES" -le 720 ] || { echo "--minutes must be 1..720" >&2; exit 2; }
if [ "$UNDO" = 1 ]; then
  [ -z "$BSSID" ] || { echo "--undo takes no BSSID" >&2; exit 2; }
else
  [ -n "$BSSID" ] || { usage >&2; exit 2; }
  BSSID=$(printf '%s' "$BSSID" | tr 'a-f' 'A-F')
  [[ "$BSSID" =~ ^([0-9A-F]{2}:){5}[0-9A-F]{2}$ ]] || { echo "not a BSSID: $BSSID" >&2; exit 2; }
fi

# The remote half. Runs on the Pi under bash with:
#   MODE=check|apply|undo  BSSID=AA:BB:.. (empty: status only)  MINUTES=N
#   SUDO=sudo (tests: empty)  GSTATE=guard state file (tests: a temp path)
# Exit codes: 0 = done / nothing to do, 10 = change needed (check mode),
#             11 = locked but not on the target yet (switching), 1 = refused/failed.
read -r -d '' REMOTE_SCRIPT <<'REMOTE_EOF' || true
set -euo pipefail
SUDO="${SUDO-sudo}"
MODE="${MODE:-check}"
GSTATE="${GSTATE:-/run/pi-helper-ap-guard.down}"
TIMER=pi-helper-ap-revert
GUARD=pi-helper-ap-guard
host=$(hostname)

# The profile is addressed by UUID everywhere: two profiles can share a name,
# which makes `nmcli connection modify/up <name>` ambiguous. The name is only
# for messages (-g escapes ':' and '\' in it; undo that for display).
uuid=$(nmcli -g GENERAL.CON-UUID device show wlan0 2>/dev/null || true)
if [ -z "$uuid" ] || [ "$uuid" = "--" ]; then
  echo "$host: wlan0 has no active connection; refusing (fix the wifi first)" >&2
  exit 1
fi
conn=$({ nmcli -g GENERAL.CONNECTION device show wlan0 2>/dev/null || true; } | sed 's/\\\(.\)/\1/g')
conn=${conn:-$uuid}

# nmcli -t/-g escape ':' inside fields as '\:'.
wifi_list() { # $1 = no|yes (yes: a fresh scan, ~3 s off-channel, no settings change)
  { nmcli -t -f IN-USE,BSSID,CHAN,SIGNAL device wifi list ifname wlan0 --rescan "$1" 2>/dev/null || true; } \
    | sed 's/\\:/-/g'
}
scan=$(wifi_list no)
current=$(printf '%s\n' "$scan" | awk -F: '$1=="*" {print $2; exit}' | tr '-' ':')
lock=$({ nmcli -g 802-11-wireless.bssid connection show uuid "$uuid" 2>/dev/null || true; } | sed 's/\\:/:/g' | tr 'a-f' 'A-F')
timer=0
if systemctl is-active --quiet "$TIMER.timer" 2>/dev/null; then timer=1; fi
pinned=0
if [ -n "$lock" ] || [ "$timer" = 1 ]; then pinned=1; fi

state="$host: profile '$conn', on AP ${current:-unknown}"
[ "$pinned" = 1 ] && state="$state, pin active (lock ${lock:-none}, revert timer $([ "$timer" = 1 ] && echo armed || echo off))"
echo "$state"

# Shell snippets run later by systemd (as root, under sh) on the Pi; "$1" is
# the profile's UUID.
# UNPIN clears the lock, then checks that it never reached the profile's file
# on disk (see the header). GENERAL.FILENAME may not be offered by every
# nmcli; the connection list's FILENAME column is the fallback.
UNPIN='nmcli connection modify --temporary uuid "$1" 802-11-wireless.bssid ""
f=$(nmcli -e no -g GENERAL.FILENAME connection show uuid "$1" 2>/dev/null || true)
[ -n "$f" ] || f=$(nmcli -e no -g UUID,FILENAME connection show 2>/dev/null \
  | while IFS=: read -r u p; do [ "$u" != "$1" ] || echo "$p"; done)
if [ -z "$f" ]; then
  echo "pi-helper-ap: note: no file name for profile $1 from nmcli; not checking it for a saved BSSID lock"
elif grep -q "^bssid=" "$f" 2>/dev/null; then
  echo "pi-helper-ap: WARNING: $f has a bssid= line: the AP lock was saved to disk (a non-temporary nmcli modify ran during the test) and will survive reboots; remove the line (or nmcli connection modify uuid $1 802-11-wireless.bssid \"\")" >&2
fi
systemctl stop pi-helper-ap-guard.timer pi-helper-ap-revert.timer 2>/dev/null || true
nmcli --wait 45 connection up uuid "$1"'
PIN='nmcli connection modify --temporary uuid "$1" 802-11-wireless.bssid "$2" && nmcli --wait 45 connection up uuid "$1" && exit 0
'"$UNPIN"'
exit 1'
# The guard only checks that wlan0 is connected. It deliberately does not ping
# the gateway: on these Pis' failure mode small pings keep working while bulk
# traffic stalls, so a ping guard would pass on exactly the AP it should end.
# An AP that keeps the Pi associated but unusable is ended by the revert timer.
GUARD_SH='case "$(nmcli -g GENERAL.STATE device show wlan0 2>/dev/null)" in
  100*) rm -f '"$GSTATE"'; exit 0 ;;
esac
if [ -e '"$GSTATE"' ]; then
  rm -f '"$GSTATE"'
'"$UNPIN"'
else
  touch '"$GSTATE"'
fi'

if [ "$MODE" = undo ]; then
  if [ "$pinned" = 0 ]; then
    echo "$host: no lock or revert timer is active, nothing to undo"
    exit 0
  fi
  $SUDO systemctl stop "$GUARD.timer" "$TIMER.timer" 2>/dev/null || true
  $SUDO rm -f "$GSTATE"
  $SUDO systemd-run --unit="pi-helper-ap-unpin-$(date +%s)" --collect \
    sh -c "$UNPIN" sh "$uuid" >/dev/null
  echo "$host: v timers stopped; clearing the lock and re-activating '$conn' (wifi blips for a few seconds)"
  exit 0
fi

if [ -z "${BSSID:-}" ]; then
  # Status only (the --undo pre-check and check): 10 = a pin is active.
  [ "$pinned" = 1 ] && exit 10
  echo "$host: no pin active"
  exit 0
fi

# An active pin's status depends only on the lock, the timer and the current
# AP: never on the target's signal or scan visibility, and it must not trigger
# an off-channel scan while the radio is still associating.
if [ "$lock" = "$BSSID" ] && [ "$timer" = 1 ]; then
  if [ "$current" = "$BSSID" ]; then
    echo "$host: already pinned to $BSSID, nothing to do"
    exit 0
  fi
  if [ "$MODE" = check ]; then
    echo "$host: locked to $BSSID but not associated with it yet (switching)"
    exit 11
  fi
fi

# From here on a new lock is about to be set.
retries=$(nmcli -g connection.autoconnect-retries connection show uuid "$uuid" 2>/dev/null || true)
retries=${retries%% *}
if [ "$retries" != 0 ]; then
  echo "$host: profile '$conn' has connection.autoconnect-retries=${retries:-unknown}, not 0; refusing." >&2
  echo "$host:   pi-helper sets it to 0 at startup with a saved (non-temporary) nmcli modify, which would" >&2
  echo "$host:   write this temporary lock to disk. Start pi-helper once first, then lock." >&2
  exit 1
fi

find_target() { printf '%s\n' "$scan" | awk -F: -v b="$(printf '%s' "$BSSID" | tr ':' '-')" '$2==b {print $3" "$4; exit}'; }
target=$(find_target)
if [ -z "$target" ]; then
  echo "$host: $BSSID not in the cached scan list; scanning once (wifi off-channel for ~3 s)"
  scan=$(wifi_list yes)
  target=$(find_target)
fi
if [ -z "$target" ]; then
  echo "$host: $BSSID is not in wlan0's scan list; refusing (it may be out of range)" >&2
  exit 1
fi
set -- $target
echo "$host: target $BSSID is on channel $1 at signal $2%"
if [ "$2" -lt 30 ]; then
  echo "$host: signal $2% is too weak to test on; refusing" >&2
  exit 1
fi

echo "$host: would arm a ${MINUTES}-minute revert timer and a disconnect guard, then lock '$conn' to $BSSID"
[ "$MODE" = check ] && exit 10

# Arm the revert and the guard first (replacing any earlier ones), then
# switch. All run as transient systemd units, so they carry on even if this
# SSH session dies when the wifi re-associates.
$SUDO systemctl stop "$GUARD.timer" "$TIMER.timer" 2>/dev/null || true
$SUDO systemctl reset-failed "$GUARD.service" "$TIMER.service" 2>/dev/null || true
$SUDO rm -f "$GSTATE"
$SUDO systemd-run --unit="$TIMER" --collect --on-active="${MINUTES}min" \
  --timer-property=AccuracySec=10s \
  sh -c "$UNPIN" sh "$uuid" >/dev/null
$SUDO systemd-run --unit="$GUARD" --collect --on-active=60s --on-unit-active=60s \
  --timer-property=AccuracySec=5s \
  sh -c "$GUARD_SH" sh "$uuid" >/dev/null
$SUDO systemd-run --unit="pi-helper-ap-pin-$(date +%s)" --collect \
  sh -c "$PIN" sh "$uuid" "$BSSID" >/dev/null
echo "$host: v revert armed for ${MINUTES} min and guard armed; locking to $BSSID now (wifi blips for a few seconds)"
REMOTE_EOF

# Generous keepalives: these Pis' uplinks can stall for tens of seconds.
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=6)

run_check() { # prints the remote report; returns the remote exit code
  # No set +e/-e here: toggling errexit inside a function changes it for the
  # caller too. Capture the status with || instead.
  local out rc=0
  out=$(ssh -o BatchMode=yes "${SSH_OPTS[@]}" "$REMOTE" \
    "MODE=check BSSID='$BSSID' MINUTES='$MINUTES' bash -s" <<<"$REMOTE_SCRIPT" 2>&1) || rc=$?
  printf '%s\n' "$out"
  if [ "$rc" = 255 ]; then
    # The session died, often just as it closed: a stalled uplink can lose
    # the final exit status. If the report itself is complete, trust it.
    if grep -q "already pinned to" <<<"$out"; then
      echo "(ssh dropped after the check finished; using its report)"; rc=0
    elif grep -q "not associated with it yet" <<<"$out"; then
      echo "(ssh dropped after the check finished; using its report)"; rc=11
    elif grep -q "would arm" <<<"$out"; then
      echo "(ssh dropped after the check finished; using its report)"; rc=10
    elif grep -q "no pin active" <<<"$out"; then
      echo "(ssh dropped after the check finished; using its report)"; rc=0
    fi
  fi
  return "$rc"
}

echo "=== Checking $REMOTE ==="
set +e
run_check
rc=$?
set -e
if [ "$UNDO" = 1 ]; then
  case "$rc" in
    0) echo "nothing to undo"; exit 0 ;;
    10) ;;
    *) echo "x check failed on $REMOTE (exit $rc)" >&2; exit "$rc" ;;
  esac
else
  case "$rc" in
    0) exit 0 ;;
    10) ;;
    11) # A lock is set but not on the target yet; applying again re-locks.
        echo "note: re-applying restarts the revert timer: the lock will last the full $MINUTES min from now" ;;
    *) echo "x check failed on $REMOTE (exit $rc)" >&2; exit "$rc" ;;
  esac
fi

if [ "$CHECK" = 1 ]; then
  echo "(--check: nothing changed)"
  exit 0
fi

if [ "$UNDO" = 1 ]; then
  what="End the AP lock on $REMOTE now (wifi blips briefly)"
else
  what="Lock $REMOTE to $BSSID for $MINUTES min (wifi blips briefly; reverts automatically)"
fi
if [ "$YES" != 1 ]; then
  printf '%s? [y/N] ' "$what"
  answer=""
  read -r answer || true  # EOF (no terminal) counts as no
  case "$answer" in y|Y|yes) ;; *) echo "aborted, nothing changed"; exit 1 ;; esac
fi

# The remote half travels inside the command itself (base64), in the same
# session that runs it: stdin must stay free for sudo's password prompt, and
# a separate upload step would wait on a reply from the Pi, which is exactly
# what a stalled uplink loses.
B64=$(printf '%s\n' "$REMOTE_SCRIPT" | base64 | tr -d '\n')
mode=apply; [ "$UNDO" = 1 ] && mode=undo
echo "=== Applying on $REMOTE (sudo will ask for your password) ==="
set +e
ssh -t "${SSH_OPTS[@]}" "$REMOTE" \
  "f=\$(mktemp /tmp/wifi-pin-ap.XXXXXX) && echo '$B64' | base64 -d > \"\$f\" && MODE=$mode BSSID='$BSSID' MINUTES='$MINUTES' bash \"\$f\"; rc=\$?; rm -f \"\$f\"; exit \$rc"
rc=$?
set -e
# 255 = the SSH session died, which is expected when the wifi re-associates;
# the check below shows what actually happened.
case "$rc" in 0|255) ;; *) echo "x apply failed on $REMOTE (exit $rc)" >&2; exit "$rc" ;; esac

echo "=== Waiting for $REMOTE to settle, then checking ==="
out=""
for i in $(seq 1 12); do
  sleep "${PIN_SETTLE_SECONDS:-10}"
  set +e
  out=$(run_check)
  rc=$?
  set -e
  case "$rc" in
    10) if [ "$UNDO" = 1 ]; then
          # The unpin unit may still be running: keep waiting for it.
          echo "  (lock still active, unlocking: $((i * ${PIN_SETTLE_SECONDS:-10}))s)"
          continue
        fi
        echo "$out"; break ;;
    0|1) echo "$out"; break ;;
    11) echo "  (locked, still associating: $((i * ${PIN_SETTLE_SECONDS:-10}))s)" ;;
    *) echo "  (not reachable yet: $((i * ${PIN_SETTLE_SECONDS:-10}))s)" ;;
  esac
done
if [ "$UNDO" = 1 ]; then
  # Only a check that answered (exit 0) and reported no pin confirms it.
  if [ "$rc" = 0 ] && grep -q "no pin active" <<<"$out"; then
    echo "v unlocked"
  elif [ "$rc" = 10 ]; then
    echo "x the lock still looks active on $REMOTE" >&2; exit 1
  else
    echo "x could not confirm that the lock ended on $REMOTE (last check: exit $rc); look again with: $0 --check --undo $REMOTE" >&2
    exit 1
  fi
else
  grep -q "already pinned to $BSSID" <<<"$out" \
    || { echo "x $REMOTE is not on $BSSID. If the lock failed it was cleared and the Pi is back on its usual AP; otherwise the guard and revert timer still run (check with --check, end with --undo)" >&2; exit 1; }
  echo "v $REMOTE is locked to $BSSID; it reverts by itself in $MINUTES min (or run with --undo)"
fi
