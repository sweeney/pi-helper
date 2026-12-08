#!/usr/bin/env bash
# radiolog.sh: run a small logger ON a Pi that records its own radio's view of
# the wifi link every few seconds, so a stall can be timed to the second even
# while SSH from outside can't get through. Run from the Mac:
#
#   tools/fieldlog/radiolog.sh [options] start|stop|status|fetch HOST...
#
#   HOST is an ssh name, or NAME=ADDRESS (tanktemp=192.0.2.4) to reach ADDRESS
#   and file the fetched log under NAME.
#
#   start   copy the sampler to ~/radiolog on HOST and start it (if it isn't
#           already running). It stops by itself after --hours, or when the
#           log reaches --max-mb.
#   stop    stop it (does nothing if it isn't running).
#   status  is it running, how big is the log, what was the last sample.
#   fetch   copy the log into field-data/HOST/radiolog/ (resumes; safe to
#           repeat).
#
# Options:
#   --check        read-only: take one sample on HOST and print it, change
#                  nothing (no files, no processes).
#   --yes          don't ask before starting or stopping.
#   --interval S   seconds between samples (default 2).
#   --hours H      stop after H hours (default 24).
#   --max-mb N     stop when the log reaches N MB (default 50).
#
# What it changes on the Pi: a directory ~/radiolog (the sampler script, a pid
# file, radio.log) and one background process under your own user. No sudo, no
# config, nothing persistent: it does not survive a reboot. To remove it all:
# stop, fetch, then `rm -r ~/radiolog` on the Pi.
#
# Each sample is one line of key=value fields:
#   ts          UTC time, to the millisecond
#   tx_failed   frames the Pi gave up sending (no ACK after every retry)
#   tx_packets, rx_packets, tx_bytes, rx_bytes   from iw station dump
#   signal, tx_rate, rx_rate   dBm and Mbit/s, from iw station dump
#   inactive_ms ms since the AP last heard from the Pi (iw)
#   assoc       1 if iw reports a station (associated), else 0
#   retrans     TCP RetransSegs (all TCP, cumulative)
#   gw_ms       ping RTT to the default gateway, or "lost" / "none"
#   gw_big_ms   the same with a full-size frame (1472-byte payload, don't
#               fragment). Small and big pings are single frames, never
#               aggregated, so if both get through while bulk data fails,
#               neither frame size nor signal is the cause.
set -euo pipefail

INTERVAL=2
HOURS=24
MAX_MB=50
CHECK=""
YES=""
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=5 -o ServerAliveCountMax=6)
HERE="$(cd "$(dirname "$0")" && pwd)"
OUT_ROOT="${RADIOLOG_OUT:-$HERE/../../field-data}"

usage() { sed -n '2,/^set -euo/p' "$0" | sed 's/^# \{0,1\}//; /^set -euo/d'; exit "${1:-0}"; }
die() { echo "  x $*" >&2; exit 1; }

# The sampler runs on the Pi. Arguments: interval, stop-at (epoch s), max bytes.
SAMPLER='#!/usr/bin/env bash
# radiolog sampler (installed by radiolog.sh). One key=value line per sample.
set -u
interval=$1; stop_at=$2; max_bytes=$3
dir=$(cd "$(dirname "$0")" && pwd)
log=$dir/radio.log
export PATH="$PATH:/usr/sbin:/sbin"
sample() {
  local st gw rtt big line
  st=$(iw dev wlan0 station dump 2>/dev/null)
  line="ts=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)"
  if [ -n "$st" ]; then
    line="$line assoc=1 $(awk -F":" "
      /tx failed/   {printf \"tx_failed=%d \", \$2}
      /tx packets/  {printf \"tx_packets=%d \", \$2}
      /rx packets/  {printf \"rx_packets=%d \", \$2}
      /tx bytes/    {printf \"tx_bytes=%d \", \$2}
      /rx bytes/    {printf \"rx_bytes=%d \", \$2}
      /inactive time/ {printf \"inactive_ms=%d \", \$2}
      /^[ \t]*signal:/ {split(\$2,a,\" \"); for(i in a) if(a[i]~/^-?[0-9]+$/){printf \"signal=%s \", a[i]; break}}
      /tx bitrate/  {split(\$2,a,\" \"); printf \"tx_rate=%s \", a[1]}
      /rx bitrate/  {split(\$2,a,\" \"); printf \"rx_rate=%s \", a[1]}
    " <<<"$st")"
  else
    line="$line assoc=0 "
  fi
  line="$line retrans=$(awk "\$1==\"Tcp:\" && !h {for(i=2;i<=NF;i++) if(\$i==\"RetransSegs\") c=i; h=1; next} \$1==\"Tcp:\" {print \$c}" /proc/net/snmp 2>/dev/null)"
  gw=$(ip route show default dev wlan0 2>/dev/null | awk "{print \$3; exit}")
  if [ -z "$gw" ]; then rtt=none; big=none
  else
    rtt=$(ping -n -c1 -W1 "$gw" 2>/dev/null | sed -n "s/.*time=\([0-9.]*\).*/\1/p")
    [ -n "$rtt" ] || rtt=lost
    big=$(ping -n -c1 -W1 -s 1472 -M do "$gw" 2>/dev/null | sed -n "s/.*time=\([0-9.]*\).*/\1/p")
    [ -n "$big" ] || big=lost
  fi
  echo "$line gw_ms=$rtt gw_big_ms=$big"
}
if [ "${4:-}" = once ]; then sample; exit 0; fi
while :; do
  [ "$(date +%s)" -lt "$stop_at" ] || { echo "# stopped: time limit $(date -u +%FT%TZ)" >> "$log"; break; }
  if [ -e "$log" ] && [ "$(stat -c %s "$log" 2>/dev/null || wc -c < "$log")" -ge "$max_bytes" ]; then
    echo "# stopped: size limit $(date -u +%FT%TZ)" >> "$log"; break
  fi
  sample >> "$log"
  sleep "$interval"
done
rm -f "$dir/pid"
'

SSH_TRIES="${SSH_TRIES:-5}"
RETRY_SLEEP="${RETRY_SLEEP:-10}"

# remote runs a command on the Pi, retrying when SSH itself fails (exit 255),
# as it often does mid-stall. Only for commands that are safe to repeat. Input
# for the remote command goes in REMOTE_IN (REMOTE_IN=... remote CMD), so a
# retry can send it again.
REMOTE_IN=""
remote() {
  local i rc
  for i in $(seq "$SSH_TRIES"); do
    rc=0
    printf '%s' "$REMOTE_IN" | ssh "${SSH_OPTS[@]}" "$host" "$@" || rc=$?
    [ "$rc" = 255 ] || return "$rc"
    [ "$i" -lt "$SSH_TRIES" ] || break
    echo "  (ssh to $host failed, retrying in ${RETRY_SLEEP}s: $i/$SSH_TRIES)" >&2
    sleep "$RETRY_SLEEP"
  done
  return 255
}

# remote_once runs a command that must not run twice (starting the sampler).
remote_once() { ssh "${SSH_OPTS[@]}" "$host" "$@" </dev/null; }

# running: prints the pid if the sampler is running on $host.
running() {
  remote 'p=$(cat ~/radiolog/pid 2>/dev/null) || exit 0
    [ -n "$p" ] && kill -0 "$p" 2>/dev/null && ps -p "$p" -o args= 2>/dev/null | grep -q sampler.sh && echo "$p" || true'
}

confirm() {
  [ -n "$YES" ] && return 0
  printf '%s [y/N] ' "$1"
  local a; read -r a </dev/tty || a=""
  [ "$a" = y ] || [ "$a" = Y ] || { echo "  not done"; exit 1; }
}

do_check() {
  echo "=== $host: one sample (read-only) ==="
  REMOTE_IN="$SAMPLER" remote 'bash -s -- 0 0 0 once'
}

do_start() {
  local pid
  remote 'command -v iw >/dev/null || [ -x /usr/sbin/iw ]' || die "$host: iw is not installed (sudo apt install iw); nothing changed"
  pid=$(running)
  if [ -n "$pid" ]; then echo "  v $host: already running (pid $pid); nothing changed"; return 0; fi
  local mb_day=$(( 86400 / INTERVAL * 230 / 1000000 ))
  echo "=== $host: about to start the radio logger ==="
  echo "    every ${INTERVAL}s for ${HOURS}h (or until ${MAX_MB} MB), about ${mb_day} MB/day, into ~/radiolog/radio.log"
  confirm "    start it on $host?"
  REMOTE_IN="$SAMPLER" remote 'mkdir -p ~/radiolog && cat > ~/radiolog/sampler.sh && chmod 755 ~/radiolog/sampler.sh'
  # Separate statements: in "a && b && cmd &" the & would background the whole
  # chain, leaving a subshell that holds this SSH session open.
  remote_once "cd ~/radiolog || exit 1
    echo '# started $(date -u +%FT%TZ) interval=${INTERVAL}s hours=${HOURS} max_mb=${MAX_MB}' >> radio.log
    \$(command -v setsid) nohup ./sampler.sh ${INTERVAL} \$(( \$(date +%s) + ${HOURS} * 3600 )) $(( MAX_MB * 1000000 )) </dev/null >/dev/null 2>&1 &
    echo \$! > ~/radiolog/pid"
  # If the launch's own SSH session died, it may still have started: ask.
  pid=$(running)
  [ -n "$pid" ] || die "$host: the logger did not start; see ~/radiolog on the Pi"
  echo "  v $host: running (pid $pid)"
}

do_stop() {
  local pid; pid=$(running)
  if [ -z "$pid" ]; then echo "  v $host: not running; nothing to stop"; return 0; fi
  confirm "    stop the radio logger on $host (pid $pid)?"
  remote "kill $pid; for i in 1 2 3 4 5 6 7 8 9 10; do kill -0 $pid 2>/dev/null || break; sleep 0.5; done; rm -f ~/radiolog/pid"
  [ -z "$(running)" ] && echo "  v $host: stopped" || die "$host: pid $pid is still running"
}

do_status() {
  local pid; pid=$(running)
  if [ -n "$pid" ]; then echo "=== $host: running (pid $pid) ==="; else echo "=== $host: not running ==="; fi
  remote 'f=~/radiolog/radio.log; [ -e $f ] || { echo "    no log yet"; exit 0; }
    echo "    $(grep -vc "^#" $f) samples, $(du -h $f | cut -f1)"; echo "    last: $(tail -n1 $f)"'
}

# fetch copies the log, resuming a partial copy. A stall can cut rsync off
# mid-copy, so it retries like remote() does, and fails loudly if every try
# fails rather than reporting a stale local copy as fetched.
do_fetch() {
  local dest="$OUT_ROOT/$name/radiolog" i rc head
  mkdir -p "$dest"
  # --append only adds what's past the local copy's end, so if the logger was
  # restarted since the last fetch (a new log with a new "# started" line),
  # keep the old copy under another name and fetch the new log whole. (macOS
  # ships openrsync, which has no --append-verify.)
  if [ -s "$dest/radio.log" ]; then
    head=$(remote 'head -n1 ~/radiolog/radio.log 2>/dev/null || true')
    if [ "$head" != "$(head -n1 "$dest/radio.log")" ]; then
      i=1; while [ -e "$dest/radio.log.$i" ]; do i=$((i + 1)); done
      mv "$dest/radio.log" "$dest/radio.log.$i"
      echo "  ($host: the logger was restarted; the earlier log is kept as $dest/radio.log.$i)"
    fi
  fi
  for i in $(seq "$SSH_TRIES"); do
    rc=0
    rsync --partial --append --compress --timeout=30 -e "ssh ${SSH_OPTS[*]}" "$host:radiolog/radio.log" "$dest/radio.log" || rc=$?
    [ "$rc" = 0 ] && break
    [ "$i" -lt "$SSH_TRIES" ] || die "$host: fetch failed (rsync exit $rc); the local copy may be out of date"
    echo "  (fetch from $host failed, rsync exit $rc, retrying in ${RETRY_SLEEP}s: $i/$SSH_TRIES)" >&2
    sleep "$RETRY_SLEEP"
  done
  echo "  v $host: $(grep -vc '^#' "$dest/radio.log") samples in $dest/radio.log"
}

cmd=""; hosts=()
while [ $# -gt 0 ]; do
  case "$1" in
    --check) CHECK=1 ;;
    --yes) YES=1 ;;
    --interval) INTERVAL="${2:?}"; shift ;;
    --hours) HOURS="${2:?}"; shift ;;
    --max-mb) MAX_MB="${2:?}"; shift ;;
    -h|--help) usage 0 ;;
    start|stop|status|fetch) cmd="$1" ;;
    -*) echo "unknown option $1" >&2; usage 2 ;;
    *) hosts+=("$1") ;;
  esac
  shift
done
[ ${#hosts[@]} -gt 0 ] || usage 2
[ -n "$cmd" ] || [ -n "$CHECK" ] || usage 2
[[ "$INTERVAL" =~ ^[0-9]+$ ]] && [ "$INTERVAL" -ge 1 ] || die "--interval must be a whole number of seconds >= 1"
[[ "$HOURS" =~ ^[0-9]+$ ]] && [ "$HOURS" -ge 1 ] || die "--hours must be a whole number >= 1"
[[ "$MAX_MB" =~ ^[0-9]+$ ]] && [ "$MAX_MB" -ge 1 ] || die "--max-mb must be a whole number >= 1"

rc=0
# Each host runs in its own subshell so one failure doesn't stop the rest.
# The subshell is run as a plain statement, not as "( ... ) || ...": in that
# position bash ignores set -e inside it, and a failed ssh would carry on as
# if it had worked (status saying "not running", fetch saying "fetched").
for h in "${hosts[@]}"; do
  name="${h%%=*}"; host="${h#*=}"
  set +e; ( set -e; if [ -n "$CHECK" ]; then do_check; else "do_$cmd"; fi ); r=$?; set -e
  [ "$r" = 0 ] && continue
  rc=1
  if [ -n "$CHECK" ]; then echo "  x $host: no sample (ssh failed)" >&2; else echo "  x $host: $cmd failed" >&2; fi
done
exit "$rc"
