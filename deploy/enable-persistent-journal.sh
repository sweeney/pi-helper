#!/usr/bin/env bash
# Make a Pi keep its systemd journal across reboots.
#
# Raspberry Pi OS ships /usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf
# (Storage=volatile), so a Pi that is power-cycled to end a wifi outage loses
# every log of that outage. This adds a drop-in that sorts after it:
#
#   /etc/systemd/journald.conf.d/90-pi-helper-persistent.conf
#     [Journal]
#     Storage=persistent
#     SystemMaxUse=100M
#
# then restarts systemd-journald, which only affects logging (no network or
# service restarts). Safe to re-run: does nothing if the journal is already
# persistent, meaning both configured so AND journald actually writing to
# /var/log/journal. Configured but not active (journald never restarted, or
# the restart failed) gets just the restart and flush.
#
# Usage:
#   deploy/enable-persistent-journal.sh [--check] [--yes] user@host
#
#   --check   report what would change, change nothing (no sudo needed)
#   --yes     don't prompt before changing the Pi
#
# sudo on the Pi asks for your password (only pi-helper's own commands are
# NOPASSWD), so run this from a terminal.

set -euo pipefail

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; }

CHECK=0
YES=0
REMOTE=""
for arg in "$@"; do
  case "$arg" in
    --check) CHECK=1 ;;
    --yes) YES=1 ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "unknown option: $arg" >&2; usage >&2; exit 2 ;;
    *) [ -z "$REMOTE" ] || { echo "only one host, please" >&2; exit 2; }; REMOTE="$arg" ;;
  esac
done
[ -n "$REMOTE" ] || { usage >&2; exit 2; }

# The remote half. It runs on the Pi under bash, with:
#   MODE=check|apply   ROOT=/ (tests point it at a scratch tree)
#   SUDO=sudo          (tests set it empty)
# Exit codes: 0 = already persistent / done, 10 = change needed (check mode).
read -r -d '' REMOTE_SCRIPT <<'REMOTE_EOF' || true
set -euo pipefail
ROOT="${ROOT:-/}"
SUDO="${SUDO-sudo}"
DROPIN_DIR="${ROOT%/}/etc/systemd/journald.conf.d"
DROPIN="$DROPIN_DIR/90-pi-helper-persistent.conf"
JOURNAL_DIR="${ROOT%/}/var/log/journal"
RUN_JOURNAL_DIR="${ROOT%/}/run/log/journal"
WANT=$'[Journal]\nStorage=persistent\nSystemMaxUse=100M'

MACHINE_ID_FILE="${ROOT%/}/etc/machine-id"

effective_storage() {
  # cat-config prints journald.conf and its drop-ins in precedence order;
  # the last Storage= wins.
  systemd-analyze cat-config systemd/journald.conf 2>/dev/null \
    | sed -n 's/^[[:space:]]*Storage[[:space:]]*=[[:space:]]*//p' | tail -n 1
}

configured_persistent() { # $1 = effective Storage=
  [ "$1" = "persistent" ] || { [ "$1" = "auto" ] && [ -d "$JOURNAL_DIR" ]; }
}

journald_writes_persistent() {
  # What journald is DOING, not what it is configured to do: a drop-in only
  # takes effect once journald restarts (and the journal is flushed).
  # journald has one active system journal: in /run while volatile, in /var
  # once persistent (a flush moves it there and removes the /run one).
  # Archived files (system@...journal) and files left from an earlier
  # persistent period don't count.
  local mid
  mid=$(cat "$MACHINE_ID_FILE" 2>/dev/null || true)
  if [ -n "$mid" ]; then
    [ -f "$JOURNAL_DIR/$mid/system.journal" ] && [ ! -e "$RUN_JOURNAL_DIR/$mid/system.journal" ]
    return
  fi
  # No machine-id to go on: ask journalctl which system journal is online.
  { journalctl --header 2>/dev/null || true; } | awk '
    /^File path:/ { p = $3 }
    /^State:/ && $2 == "ONLINE" && p ~ /^\/var\/log\/journal\/.*\/system\.journal$/ { found = 1 }
    END { exit !found }'
}

host=$(hostname)
storage=$(effective_storage)
storage=${storage:-auto}
echo "$host: journal Storage=$storage"

if configured_persistent "$storage"; then
  if journald_writes_persistent; then
    echo "$host: already persistent, nothing to do"
    exit 0
  fi
  echo "$host: configured persistent, but journald is not writing to $JOURNAL_DIR (not restarted since, or the restart failed)"
  echo "$host: would restart systemd-journald and flush the journal to $JOURNAL_DIR"
  [ "${MODE:-check}" = "check" ] && exit 10
  $SUDO mkdir -p "$JOURNAL_DIR"
else
  avail_kb=$(df -Pk "${ROOT%/}/" | awk 'NR==2 {print $4}')
  if [ "${avail_kb:-0}" -lt 512000 ]; then
    echo "$host: only $((avail_kb / 1024)) MB free on /, refusing (need 500 MB)" >&2
    exit 1
  fi

  echo "$host: would write $DROPIN:"
  printf '%s\n' "$WANT" | sed 's/^/    /'
  echo "$host: would create $JOURNAL_DIR (if missing) and restart systemd-journald"
  [ "${MODE:-check}" = "check" ] && exit 10

  $SUDO mkdir -p "$DROPIN_DIR" "$JOURNAL_DIR"
  printf '%s\n' "$WANT" | $SUDO tee "$DROPIN.tmp" >/dev/null
  $SUDO mv "$DROPIN.tmp" "$DROPIN"
fi

# tmpfiles gives /var/log/journal its systemd-journal group, setgid bit and
# ACLs. Without them journald still works, but adm users can't read the
# journal, so a failure is worth a loud warning rather than an abort.
if ! $SUDO systemd-tmpfiles --create --prefix /var/log/journal; then
  echo "$host: ! WARNING: systemd-tmpfiles failed, so $JOURNAL_DIR may lack its systemd-journal group, setgid bit and ACLs (adm users may not be able to read the journal)." >&2
  echo "$host: !   fix with: sudo systemd-tmpfiles --create --prefix /var/log/journal" >&2
fi
$SUDO systemctl restart systemd-journald
$SUDO journalctl --flush

storage=$(effective_storage)
storage=${storage:-auto}
if ! configured_persistent "$storage"; then
  echo "$host: x after the change, effective Storage is still '$storage'" >&2
  exit 1
fi
if ! journald_writes_persistent; then
  echo "$host: x journald was restarted but is still not writing to $JOURNAL_DIR (see: journalctl -u systemd-journald)" >&2
  exit 1
fi
echo "$host: v journal is now persistent ($(journalctl --disk-usage 2>/dev/null | sed 's/.*take up //'))"
REMOTE_EOF

# Upload the remote half once (stdin is free here; the apply step needs the
# terminal for sudo's password prompt), and remove it on exit.
echo "=== Checking $REMOTE ==="
RFILE=$(ssh -o BatchMode=yes -o ConnectTimeout=10 "$REMOTE" 'f=$(mktemp /tmp/persistent-journal.XXXXXX) && cat > "$f" && echo "$f"' <<<"$REMOTE_SCRIPT") \
  || { echo "x could not reach $REMOTE" >&2; exit 1; }
cleanup() { ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$REMOTE" "rm -f '$RFILE'" >/dev/null 2>&1 || true; }
trap cleanup EXIT

set +e
# -n: don't let this session read (and swallow) the local stdin, which the
# [y/N] prompt below needs. Only the apply session (-t) gets stdin, for sudo.
ssh -n -o BatchMode=yes -o ConnectTimeout=10 "$REMOTE" "MODE=check bash '$RFILE'"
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
  printf 'Make the journal on %s persistent and restart systemd-journald? [y/N] ' "$REMOTE"
  answer=""
  read -r answer || true  # EOF (no terminal) counts as no
  case "$answer" in y|Y|yes) ;; *) echo "aborted, nothing changed"; exit 1 ;; esac
fi

echo "=== Applying on $REMOTE (sudo will ask for your password) ==="
ssh -t -o ConnectTimeout=10 "$REMOTE" "MODE=apply bash '$RFILE'"
