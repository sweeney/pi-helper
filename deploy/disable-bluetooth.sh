#!/usr/bin/env bash
# Turn Bluetooth off on a Pi, without a reboot and without touching config.txt.
#
# On a Pi Zero W, Wi-Fi and Bluetooth share one 2.4 GHz radio, so a Pi that
# only needs Wi-Fi gains nothing from Bluetooth being on. This:
#
#   - stops and disables bluetooth.service, and hciuart.service where it is
#     installed (disable also removes bluetooth.service's D-Bus alias, so
#     nothing can start it on demand);
#   - soft-blocks every Bluetooth rfkill switch, through /sys/class/rfkill
#     (the rfkill tool isn't needed). systemd-rfkill saves the block at
#     shutdown and restores it at boot.
#
# It never edits /boot/firmware/config.txt and never reboots: switching the
# radio fully off (dtoverlay=disable-bt) is out of its scope.
#
# Safe to re-run: does nothing when Bluetooth is already off.
#
# Usage:
#   deploy/disable-bluetooth.sh [--check] [--yes] [--undo] user@host
#
#   --check   report what would change, change nothing (no sudo needed)
#   --yes     don't prompt before changing the Pi
#   --undo    turn Bluetooth back on: unblock, enable and start the services
#
# sudo on the Pi asks for your password (only pi-helper's own commands are
# NOPASSWD), so run this from a terminal. Wi-Fi is not touched.

set -euo pipefail

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; }

CHECK=0
YES=0
UNDO=0
REMOTE=""
for arg in "$@"; do
  case "$arg" in
    --check) CHECK=1 ;;
    --yes) YES=1 ;;
    --undo) UNDO=1 ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "unknown option: $arg" >&2; usage >&2; exit 2 ;;
    *) [ -z "$REMOTE" ] || { echo "only one host, please" >&2; exit 2; }; REMOTE="$arg" ;;
  esac
done
[ -n "$REMOTE" ] || { usage >&2; exit 2; }

# The remote half. It runs on the Pi under bash, with:
#   MODE=check|apply   WANT=off|on   SYSFS=/sys (tests point it at a scratch tree)
#   SUDO=sudo          (tests set it empty)
# Exit codes: 0 = already as wanted / done, 10 = change needed (check mode),
#             1 = failed.
read -r -d '' REMOTE_SCRIPT <<'REMOTE_EOF' || true
set -euo pipefail
SUDO="${SUDO-sudo}"
MODE="${MODE:-check}"
WANT="${WANT:-off}"
SYSFS="${SYSFS:-/sys}"
host=$(hostname)

# Units that exist on this Pi (hciuart is missing on recent images).
units=()
for u in bluetooth.service hciuart.service; do
  if systemctl cat "$u" >/dev/null 2>&1; then units+=("$u"); fi
done

# Bluetooth rfkill switches, by sysfs path.
switches=()
for d in "$SYSFS"/class/rfkill/rfkill*; do
  [ -e "$d/type" ] || continue
  [ "$(cat "$d/type")" = bluetooth ] && switches+=("$d")
done

unit_state() { # "enabled/active" style, never fails
  local e a
  e=$(systemctl is-enabled "$1" 2>/dev/null || true); a=$(systemctl is-active "$1" 2>/dev/null || true)
  echo "${e:-unknown}/${a:-unknown}"
}

# What differs from WANT.
todo=()
report() {
  todo=()
  local u s d soft
  if [ ${#units[@]} -eq 0 ]; then echo "$host: no bluetooth.service or hciuart.service installed"; fi
  for u in "${units[@]}"; do
    s=$(unit_state "$u")
    echo "$host: $u $s"
    if [ "$WANT" = off ]; then
      case "$s" in disabled/inactive|disabled/failed|masked/*|static/inactive) ;; *) todo+=("unit:$u") ;; esac
    else
      case "$s" in enabled/active|static/active) ;; *) todo+=("unit:$u") ;; esac
    fi
  done
  if [ ${#switches[@]} -eq 0 ]; then echo "$host: no Bluetooth rfkill switch (no Bluetooth hardware, or its driver isn't loaded)"; fi
  for d in "${switches[@]}"; do
    soft=$(cat "$d/soft" 2>/dev/null || echo "?")
    echo "$host: rfkill $(basename "$d") ($(cat "$d/name" 2>/dev/null || echo "?")) soft-blocked=$soft"
    if [ "$WANT" = off ] && [ "$soft" != 1 ]; then todo+=("rfkill:$d"); fi
    if [ "$WANT" = on ] && [ "$soft" != 0 ]; then todo+=("rfkill:$d"); fi
  done
}

report
if [ ${#todo[@]} -eq 0 ]; then
  echo "$host: Bluetooth is already $WANT, nothing to do"
  exit 0
fi
for t in "${todo[@]}"; do
  case "$t:$WANT" in
    unit:*:off) echo "$host: would stop and disable ${t#unit:}" ;;
    unit:*:on)  echo "$host: would enable and start ${t#unit:}" ;;
    rfkill:*:off) echo "$host: would soft-block $(basename "${t#rfkill:}")" ;;
    rfkill:*:on)  echo "$host: would unblock $(basename "${t#rfkill:}")" ;;
  esac
done
[ "$MODE" = check ] && exit 10

if [ "$WANT" = off ]; then
  # Services first, so bluetoothd isn't holding the adapter when it's blocked.
  for t in "${todo[@]}"; do
    case "$t" in unit:*) $SUDO systemctl disable --now "${t#unit:}" ;; esac
  done
  for t in "${todo[@]}"; do
    case "$t" in rfkill:*) echo 1 | $SUDO tee "${t#rfkill:}/soft" >/dev/null ;; esac
  done
else
  for t in "${todo[@]}"; do
    case "$t" in rfkill:*) echo 0 | $SUDO tee "${t#rfkill:}/soft" >/dev/null ;; esac
  done
  for t in "${todo[@]}"; do
    case "$t" in unit:*) $SUDO systemctl enable --now "${t#unit:}" ;; esac
  done
fi

report
if [ ${#todo[@]} -ne 0 ]; then
  echo "$host: x Bluetooth is still not $WANT: ${todo[*]}" >&2
  exit 1
fi
echo "$host: v Bluetooth is $WANT"
REMOTE_EOF

WANT=off; [ "$UNDO" = 1 ] && WANT=on
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=6)
# The remote half travels inside the command (base64): stdin stays free for
# the [y/N] prompt here and for sudo's password prompt on the Pi.
B64=$(printf '%s\n' "$REMOTE_SCRIPT" | base64 | tr -d '\n')
remote() { # $1 = check|apply
  printf '%s' "f=\$(mktemp /tmp/disable-bluetooth.XXXXXX) && echo '$B64' | base64 -d > \"\$f\" && MODE=$1 WANT=$WANT bash \"\$f\"; rc=\$?; rm -f \"\$f\"; exit \$rc"
}

echo "=== Checking $REMOTE ==="
set +e
ssh -n -o BatchMode=yes "${SSH_OPTS[@]}" "$REMOTE" "$(remote check)"
rc=$?
set -e
case "$rc" in
  0) exit 0 ;;
  10) ;;
  *) echo "x check failed on $REMOTE (exit $rc)" >&2; exit "$rc" ;;
esac

if [ "$CHECK" = 1 ]; then
  echo "(--check: nothing changed)"
  exit 0
fi

if [ "$YES" != 1 ]; then
  if [ "$UNDO" = 1 ]; then what="Turn Bluetooth back on on $REMOTE"; else what="Turn Bluetooth off on $REMOTE (no reboot)"; fi
  printf '%s? [y/N] ' "$what"
  answer=""
  read -r answer || true  # EOF (no terminal) counts as no
  case "$answer" in y|Y|yes) ;; *) echo "aborted, nothing changed"; exit 1 ;; esac
fi

echo "=== Applying on $REMOTE (sudo will ask for your password) ==="
ssh -t "${SSH_OPTS[@]}" "$REMOTE" "$(remote apply)"
