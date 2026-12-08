#!/usr/bin/env bash
# Tests for radiolog.sh against a fake Pi: a scratch HOME stands in for the
# Pi's home directory, and stub ssh, iw, ip, ping, date and rsync run locally.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
WORK=$(mktemp -d)
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
  pkill -f "$WORK/.*/sampler.sh" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT
PASS=0; FAILS=0
ok() { echo "  ok   $1"; PASS=$((PASS + 1)); }
fail() { echo "  FAIL $1"; FAILS=$((FAILS + 1)); }

# new_pi NAME: a fresh fake Pi. Knobs (files in $F):
#   no-iw       -> iw is not installed
#   not-assoc   -> iw reports no station (not associated)
#   ping-lost   -> the gateway doesn't answer
#   ssh-flaky N -> the first N ssh connections fail with 255 (a stall)
#   rsync-flaky N -> the first N rsync runs time out (exit 30)
# The host name pi-dead never answers.
new_pi() {
  F="$WORK/$1"
  mkdir -p "$F/bin" "$F/home" "$F/out"
  : > "$F/calls"
  cat > "$F/bin/ssh" <<EOF
#!/usr/bin/env bash
echo "ssh \${*: -1}" >> "$F/calls"
host="\${@: -2:1}"
[ "\$host" = pi-dead ] && { echo "ssh: connect to host pi-dead port 22: Operation timed out" >&2; exit 255; }
if [ -e "$F/ssh-flaky" ]; then
  n=\$(cat "$F/ssh-flaky")
  if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "$F/ssh-flaky"; echo "Timeout, server not responding." >&2; exit 255; fi
fi
cmd="\${*: -1}"
HOME="$F/home" PATH="$F/bin:\$PATH" bash -c "\$cmd"
EOF
  cat > "$F/bin/iw" <<EOF
#!/usr/bin/env bash
[ -e "$F/no-iw" ] && { echo "iw: command not found" >&2; exit 127; }
[ -e "$F/not-assoc" ] && exit 0
n=\$(( \$(cat "$F/n" 2>/dev/null || echo 0) + 1 )); echo \$n > "$F/n"
printf 'Station 02:00:00:00:00:01 (on wlan0)\n\tinactive time:\t%d ms\n\trx bytes:\t1000\n\trx packets:\t%d\n\ttx bytes:\t2000\n\ttx packets:\t%d\n\ttx failed:\t%d\n\tsignal:  \t-68 dBm\n\ttx bitrate:\t19.5 MBit/s\n\trx bitrate:\t72.2 MBit/s MCS 7 short GI\n\tbeacon interval:100\n' 10 \$((100+n)) \$((200+n)) \$((30+n))
EOF
  cat > "$F/bin/ip" <<'EOF'
#!/usr/bin/env bash
echo "default via 192.0.2.1 dev wlan0 proto dhcp src 192.0.2.10 metric 600"
EOF
  cat > "$F/bin/ping" <<EOF
#!/usr/bin/env bash
[ -e "$F/ping-lost" ] && { echo "1 packets transmitted, 0 received"; exit 1; }
case " \$* " in
  *" -s 1472 "*) [ -e "$F/big-lost" ] && { echo "1 packets transmitted, 0 received"; exit 1; }
                 echo "1480 bytes from 192.0.2.1: icmp_seq=1 ttl=64 time=9.87 ms" ;;
  *) echo "64 bytes from 192.0.2.1: icmp_seq=1 ttl=64 time=4.21 ms" ;;
esac
EOF
  # GNU date's %3N (milliseconds) isn't in macOS date.
  cat > "$F/bin/date" <<'EOF'
#!/usr/bin/env bash
case "$*" in *%3N*) /bin/date -u +%Y-%m-%dT%H:%M:%S.000Z ;; *) exec /bin/date "$@" ;; esac
EOF
  cat > "$F/bin/rsync" <<EOF
#!/usr/bin/env bash
if [ -e "$F/rsync-flaky" ]; then
  n=\$(cat "$F/rsync-flaky")
  if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "$F/rsync-flaky"; echo "rsync error: timeout in data send/receive" >&2; exit 30; fi
fi
src="\${@: -2:1}"; dest="\${@: -1}"; src="$F/home/\${src#*:}"
[ -e "\$src" ] || { echo "rsync: link_stat \$src failed" >&2; exit 23; }
case " \$* " in
  *" --append "*) if [ -e "\$dest" ]; then tail -c +\$(( \$(wc -c < "\$dest") + 1 )) "\$src" >> "\$dest"; else cp "\$src" "\$dest"; fi ;;
  *) cp "\$src" "\$dest" ;;
esac
EOF
  if [ -e "$F/no-iw-path" ]; then :; fi
  chmod +x "$F/bin"/*
}

rl() { SSH_TRIES=2 RETRY_SLEEP=0 PATH="$F/bin:$PATH" RADIOLOG_OUT="$F/out" bash "$HERE/radiolog.sh" "$@"; }

# Wait (up to ~5 s) for the fake Pi's log to reach N samples.
wait_samples() {
  local _
  for _ in $(seq 50); do
    local n; n=$(grep -vc '^#' "$F/home/radiolog/radio.log" 2>/dev/null || true)
    [ "${n:-0}" -ge "$1" ] && return 0
    /bin/sleep 0.1
  done
  return 1
}

echo "radiolog: --check takes one sample and changes nothing"
new_pi check
out=$(rl --check pi-a 2>&1)
grep -q 'assoc=1 ' <<<"$out" && ok "associated" || fail "$out"
for k in tx_failed=31 tx_packets=201 rx_packets=101 signal=-68 tx_rate=19.5 rx_rate=72.2 inactive_ms=10 gw_ms=4.21 gw_big_ms=9.87; do
  grep -q "$k" <<<"$out" || { fail "missing $k: $out"; continue; }
done
grep -q 'tx_failed=31 .*gw_ms=4.21' <<<"$out" && ok "all fields parsed" || fail "$out"
[ -z "$(ls -A "$F/home")" ] && ok "no files on the Pi" || fail "$(ls -A "$F/home")"

echo "radiolog: ssh failures mid-stall are retried; a dead Pi doesn't stop the others"
new_pi flaky
echo 1 > "$F/ssh-flaky"
set +e; out=$(rl --check pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "retrying" <<<"$out" && grep -q 'assoc=1 ' <<<"$out" && ok "sample after a failed connection" || fail "rc $rc: $out"
set +e; out=$(rl --check pi-dead pi-a 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "pi-dead: no sample" <<<"$out" && grep -q 'assoc=1 ' <<<"$out" && ok "went on to the next Pi, and exit 1" || fail "rc $rc: $out"

echo "radiolog: not associated, gateway not answering"
new_pi offair
touch "$F/not-assoc" "$F/ping-lost"
out=$(rl --check pi-a 2>&1)
grep -q 'assoc=0 ' <<<"$out" && ok "assoc=0" || fail "$out"
grep -q 'gw_ms=lost gw_big_ms=lost' <<<"$out" && ok "gw_ms=lost" || fail "$out"
new_pi bigonly
touch "$F/big-lost"
out=$(rl --check pi-a 2>&1)
grep -q 'gw_ms=4.21 gw_big_ms=lost' <<<"$out" && ok "a lost big ping alone is told apart" || fail "$out"

echo "radiolog: start, then start again, status, fetch, stop"
new_pi run
out=$(rl --yes --interval 1 start pi-a 2>&1) || true
grep -q "running (pid" <<<"$out" && ok "started" || fail "$out"
pid=$(cat "$F/home/radiolog/pid" 2>/dev/null || true); PIDS+=("$pid")
wait_samples 2 && ok "samples are being written" || fail "$(cat "$F/home/radiolog/radio.log" 2>/dev/null)"
grep -q '^# started .* interval=1s hours=24 max_mb=50' <<<"$(head -1 "$F/home/radiolog/radio.log")" && ok "start is recorded in the log" || fail "$(head -1 "$F/home/radiolog/radio.log")"
out=$(rl --yes --interval 1 start pi-a 2>&1)
grep -q "already running (pid $pid); nothing changed" <<<"$out" && ok "a second start changes nothing" || fail "$out"
[ "$(pgrep -f "$F/home/radiolog/sampler.sh" | wc -l | tr -d ' ')" -le 1 ] && ok "one sampler only" || fail "$(pgrep -fl sampler.sh)"
out=$(rl status pi-a 2>&1)
grep -qx "=== pi-a: running (pid $pid) ===" <<<"$out" && grep -q "last: ts=" <<<"$out" && ok "status" || fail "$out"
out=$(rl fetch pi-a 2>&1)
[ -s "$F/out/pi-a/radiolog/radio.log" ] && grep -q "samples in" <<<"$out" && ok "fetched" || fail "$out"
out=$(rl --yes stop pi-a 2>&1)
grep -q "stopped" <<<"$out" && ! kill -0 "$pid" 2>/dev/null && ok "stopped" || fail "$out"
out=$(rl --yes stop pi-a 2>&1)
grep -q "not running; nothing to stop" <<<"$out" && ok "a second stop does nothing" || fail "$out"

echo "radiolog: fetch"
new_pi fetch
mkdir -p "$F/home/radiolog"
printf '# started A\nts=1 a\nts=2 a\n' > "$F/home/radiolog/radio.log"
out=$(rl fetch tt=pi-a 2>&1)
cmp -s "$F/home/radiolog/radio.log" "$F/out/tt/radiolog/radio.log" && grep -q "2 samples in $F/out/tt/" <<<"$out" && ok "NAME=ADDRESS files the log under NAME" || fail "$out"
printf 'ts=3 a\n' >> "$F/home/radiolog/radio.log"
out=$(rl fetch tt=pi-a 2>&1)
cmp -s "$F/home/radiolog/radio.log" "$F/out/tt/radiolog/radio.log" && grep -q "3 samples" <<<"$out" && ok "a second fetch adds only the new samples" || fail "$out: $(cat "$F/out/tt/radiolog/radio.log")"
echo 1 > "$F/rsync-flaky"; printf 'ts=4 a\n' >> "$F/home/radiolog/radio.log"
set +e; out=$(rl fetch tt=pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "retrying" <<<"$out" && grep -q "4 samples" <<<"$out" && ok "a timed-out copy is retried" || fail "rc $rc: $out"
echo 5 > "$F/rsync-flaky"; printf 'ts=5 a\n' >> "$F/home/radiolog/radio.log"
set +e; out=$(rl fetch tt=pi-a 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "fetch failed (rsync exit 30)" <<<"$out" && ! grep -q "samples in" <<<"$out" && ok "a copy that keeps failing is an error, not 'fetched'" || fail "rc $rc: $out"
rm -f "$F/rsync-flaky"
printf '# started B\nts=1 b\n' > "$F/home/radiolog/radio.log"
out=$(rl fetch tt=pi-a 2>&1)
cmp -s "$F/home/radiolog/radio.log" "$F/out/tt/radiolog/radio.log" && grep -q "started A" "$F/out/tt/radiolog/radio.log.1" && grep -q "kept as" <<<"$out" && ok "a restarted logger's log is fetched whole; the old copy is kept" || fail "$out"
set +e; out=$(rl status pi-dead 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && ! grep -q "not running" <<<"$out" && grep -q "pi-dead: status failed" <<<"$out" && ok "status of an unreachable Pi is an error, not 'not running'" || fail "rc $rc: $out"
set +e; out=$(rl --yes stop pi-dead 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && ! grep -q "nothing to stop" <<<"$out" && ok "stop on an unreachable Pi is an error, not 'nothing to stop'" || fail "rc $rc: $out"

echo "radiolog: start asks first, and does nothing without a yes"
new_pi ask
set +e; out=$(rl start pi-a 2>&1 </dev/null); rc=$?; set -e
[ "$rc" != 0 ] && grep -q "about to start" <<<"$out" && ok "says what it will do, then declines" || fail "rc $rc: $out"
[ ! -e "$F/home/radiolog/pid" ] && ! pgrep -f "$F/home/radiolog/sampler.sh" >/dev/null && ok "nothing started" || fail "started anyway"

echo "radiolog: no iw on the Pi"
new_pi noiw
touch "$F/no-iw"; rm "$F/bin/iw"
set +e; out=$(rl --yes start pi-a 2>&1); rc=$?; set -e
if [ -x /usr/sbin/iw ] || command -v iw >/dev/null; then
  echo "  skip (this machine has iw)"
else
  [ "$rc" = 1 ] && grep -q "iw is not installed" <<<"$out" && ok "clear error" || fail "rc $rc: $out"
  [ -z "$(ls -A "$F/home")" ] && ok "nothing changed" || fail "$(ls -A "$F/home")"
fi

echo "radiolog: the sampler stops itself at its limits"
new_pi limits
mkdir -p "$F/home/radiolog"
printf '%s' "$(sed -n "/^SAMPLER='/,/^'$/p" "$HERE/radiolog.sh" | sed '1s/^SAMPLER=.//; $d')" > "$F/home/radiolog/sampler.sh"
echo 1 > "$F/home/radiolog/pid"
(cd "$F/home/radiolog" && PATH="$F/bin:$PATH" bash sampler.sh 1 $(( $(/bin/date +%s) - 1 )) 1000000)
grep -q '^# stopped: time limit' "$F/home/radiolog/radio.log" && [ ! -e "$F/home/radiolog/pid" ] && ok "time limit" || fail "$(cat "$F/home/radiolog/radio.log")"
rm -f "$F/home/radiolog/radio.log"
(cd "$F/home/radiolog" && PATH="$F/bin:$PATH" bash sampler.sh 0 $(( $(/bin/date +%s) + 60 )) 300)
grep -q '^# stopped: size limit' "$F/home/radiolog/radio.log" && [ "$(grep -vc '^#' "$F/home/radiolog/radio.log")" -le 3 ] && ok "size limit" || fail "$(cat "$F/home/radiolog/radio.log")"

echo
echo "$PASS passed, $FAILS failed"
[ "$FAILS" = 0 ]
