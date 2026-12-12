#!/usr/bin/env bash
# Tests for wifi-pin-ap.sh. Needs no Pi and no sudo.
#
# A fake Pi: stub nmcli keeps the current AP, the profile's in-memory BSSID
# lock and wlan0's state in files; stub systemd-run records each transient
# unit and runs one-shot ones at once (timers are only armed, and their
# command is saved so a test can "fire" them); stub ssh runs the remote
# command locally; stub sudo just runs its arguments.
#
#   deploy/test-wifi-pin-ap.sh

set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT="$HERE/wifi-pin-ap.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

sed -n "/<<'REMOTE_EOF'/,/^REMOTE_EOF\$/p" "$SCRIPT" | sed '1d;$d' > "$WORK/remote.sh"
[ -s "$WORK/remote.sh" ] || { echo "could not extract remote script"; exit 1; }

PASS=0
FAIL=0
ok()   { PASS=$((PASS + 1)); echo "  ok   $1"; }
fail() { FAIL=$((FAIL + 1)); echo "  FAIL $1"; }

MB='02:00:00:00:00:01'
KIT='02:00:00:00:00:0A'
FAR='02:00:00:00:00:03'
CONN='netplan-wlan0-example:net'   # a ':' in the name: nmcli -g escapes it
UUID=7d2f4a8e-0000-4000-8000-0000000000aa

# new_pi NAME CURRENT LOCK TIMER(0/1) [CONN]
# Knobs (files in $F): ksig = the target's signal; retries = the profile's
# connection.autoconnect-retries; target-hidden = target missing from the
# cached scan (NetworkManager always lists the AP in use); profile = the
# profile's file on disk; no-filename / no-list-filename = nmcli offers no
# GENERAL.FILENAME / connection-list FILENAME.
new_pi() {
  F="$WORK/$1"; mkdir -p "$F/bin"; : > "$F/calls"
  echo "$2" > "$F/current"; echo "$3" > "$F/lock"; echo "100 (connected)" > "$F/state"
  echo 45 > "$F/ksig"; echo 0 > "$F/retries"; printf '[wifi]\nssid=example\n' > "$F/profile"
  [ "$4" = 1 ] && touch "$F/unit-pi-helper-ap-revert"
  echo "${5-$CONN}" > "$F/conn"
  cat > "$F/bin/nmcli" <<EOF
#!/usr/bin/env bash
cur=\$(cat "$F/current"); lock=\$(cat "$F/lock"); conn=\$(cat "$F/conn")
esc() { printf '%s' "\$1" | sed 's/:/\\\\:/g'; }
mark() { [ "\$1" = "\$cur" ] && echo '*' || echo ' '; }
list() {
  printf '%s:%s:6:54\n' "\$(mark $MB)" "\$(esc $MB)"
  if [ ! -e "$F/target-hidden" ] || [ "\$cur" = "$KIT" ]; then
    printf '%s:%s:11:%s\n' "\$(mark $KIT)" "\$(esc $KIT)" "\$(cat "$F/ksig")"
  fi
  printf ' :%s:1:20\n' "\$(esc $FAR)"
}
# Profiles are only found by UUID; a name or a wrong UUID is an error.
case "\$*" in
  *"connection modify"*|*"connection up"*|*"connection show uuid"*)
    case "\$*" in *"uuid $UUID"*) ;; *) echo "Error: unknown connection: \$*" >&2; exit 10 ;; esac ;;
esac
case "\$*" in
  *"GENERAL.CONNECTION device show wlan0"*) esc "\$conn"; echo ;;
  *"GENERAL.CON-UUID device show wlan0"*) [ "\$conn" = "--" ] || echo "$UUID" ;;
  *"GENERAL.STATE device show wlan0"*) cat "$F/state" ;;
  *"802-11-wireless.bssid connection show uuid"*) esc "\$lock"; echo ;;
  *"connection.autoconnect-retries connection show uuid"*) cat "$F/retries" ;;
  *"GENERAL.FILENAME connection show uuid"*)
    if [ -e "$F/no-filename" ]; then echo "Error: invalid field 'FILENAME'" >&2; exit 2; fi
    echo "$F/profile" ;;
  *"UUID,FILENAME connection show"*)
    [ -e "$F/no-list-filename" ] && exit 2
    echo "00000000-0000-4000-8000-000000000001:/etc/NetworkManager/system-connections/other.nmconnection"
    echo "$UUID:$F/profile" ;;
  *"connection show"*) echo "Error: unexpected: \$*" >&2; exit 10 ;;
  *"device wifi list"*"--rescan yes"*)
    echo rescan >> "$F/scans"; rm -f "$F/target-hidden"; list ;;
  *"device wifi list"*) list ;;
  *"connection modify --temporary"*"802-11-wireless.bssid"*)
    echo "nmcli \$*" >> "$F/calls"; echo "\${@: -1}" > "$F/lock" ;;
  *"connection modify"*) echo "nmcli \$*" >> "$F/calls" ;;
  *"connection up"*)
    echo "nmcli \$*" >> "$F/calls"
    if [ -n "\$lock" ]; then
      [ -e "$F/lock-fails" ] && exit 4
      echo "\$lock" > "$F/current"
    else
      echo "$MB" > "$F/current"
    fi ;;
  *) echo "nmcli \$*" >> "$F/calls" ;;
esac
EOF
  cat > "$F/bin/systemctl" <<EOF
#!/usr/bin/env bash
case "\$1" in
  is-active) u="\${@: -1}"; [ -e "$F/unit-\${u%.timer}" ] ;;
  stop) echo "systemctl \$*" >> "$F/calls"; shift
        for u in "\$@"; do rm -f "$F/unit-\${u%.timer}"; done ;;
  *) echo "systemctl \$*" >> "$F/calls" ;;
esac
EOF
  cat > "$F/bin/systemd-run" <<EOF
#!/usr/bin/env bash
echo "systemd-run \$*" >> "$F/calls"
unit=""; timer=0
while [ \$# -gt 0 ] && [ "\${1#--}" != "\$1" ]; do
  case "\$1" in --unit=*) unit="\${1#--unit=}" ;; --on-active=*|--on-unit-active=*) timer=1 ;; esac
  shift
done
# slow-unpin: the unpin unit's work happens later (see ssh below).
if [ -e "$F/slow-unpin" ] && [ "\${unit#pi-helper-ap-unpin-}" != "\$unit" ]; then
  printf '%q ' "\$@" > "$F/deferred"
  exit 0
fi
if [ "\$timer" = 1 ]; then
  touch "$F/unit-\$unit"
  printf '%q ' "\$@" > "$F/cmd-\$unit"
  exit 0
fi
# Without --wait the real one returns once the unit starts, whatever the
# command then does.
"\$@" || true
EOF
  cat > "$F/bin/sudo" <<'EOF'
#!/usr/bin/env bash
exec "$@"
EOF
  # ssh knobs: die-after-apply = the apply session ends with 255;
  # unreachable-after-apply = every later ssh times out (255);
  # down-after-apply = wlan0 has no connection afterwards (checks exit 1).
  cat > "$F/bin/ssh" <<EOF
#!/usr/bin/env bash
if [ -e "$F/dead" ]; then echo "ssh: connect to host pi-a port 22: Operation timed out" >&2; exit 255; fi
cmd="\${@: -1}"
tty=0; for a in "\$@"; do [ "\$a" = -t ] && tty=1; done
# A deferred (slow) unpin finishes just before the second check after it.
if [ "\$tty" = 0 ] && [ -e "$F/deferred" ]; then
  echo x >> "$F/deferred-checks"
  if [ "\$(wc -l < "$F/deferred-checks")" -ge 2 ]; then
    PATH="$F/bin:\$PATH" bash -c "\$(cat "$F/deferred")"; rm -f "$F/deferred"
  fi
fi
PATH="$F/bin:\$PATH" GSTATE="$F/guard-down" bash -c "\$cmd"
rc=\$?
if [ "\$tty" = 1 ]; then
  [ -e "$F/unreachable-after-apply" ] && touch "$F/dead"
  [ -e "$F/down-after-apply" ] && echo -- > "$F/conn"
  [ -e "$F/die-after-apply" ] && exit 255
fi
exit \$rc
EOF
  chmod +x "$F/bin"/*
}
run() { # MODE [BSSID] [MINUTES]
  PATH="$F/bin:$PATH" SUDO="" GSTATE="$F/guard-down" MODE="$1" BSSID="${2-}" MINUTES="${3:-60}" bash "$WORK/remote.sh"
}
fire() { # run a saved timer command, as systemd would
  PATH="$F/bin:$PATH" bash -c "$(cat "$F/cmd-$1")"
}
wrap() { PATH="$F/bin:$PATH" PIN_SETTLE_SECONDS=0 "$SCRIPT" "$@"; }
has() { grep -q -- "$1" "$F/calls"; }

echo "check"
new_pi check "$MB" "" 0
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "exit 10 = change needed" || fail "exit $rc: $out"
grep -q "on AP $MB" <<<"$out" && ok "reports current AP" || fail "$out"
grep -q "channel 11 at signal 45%" <<<"$out" && ok "reports target channel and signal" || fail "$out"
[ ! -s "$F/calls" ] && ok "check changed nothing" || fail "ran: $(cat "$F/calls")"

echo "apply"
new_pi apply "$MB" "" 0
set +e; out=$(run apply "$KIT" 90 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "apply succeeds" || fail "exit $rc: $out"
has "--unit=pi-helper-ap-revert .*--on-active=90min" && ok "revert timer armed for --minutes" || fail "$(cat "$F/calls")"
has "--unit=pi-helper-ap-guard .*--on-active=60s --on-unit-active=60s" && ok "guard timer armed, every 60 s" || fail "$(cat "$F/calls")"
has "nmcli connection modify --temporary uuid $UUID 802-11-wireless.bssid $KIT" && ok "lock set with --temporary, by UUID" || fail "$(cat "$F/calls")"
has "nmcli --wait 45 connection up uuid $UUID" && ok "profile activated by UUID" || fail "$(cat "$F/calls")"
grep -q "sh $UUID" "$F/cmd-pi-helper-ap-revert" && grep -q "sh $UUID" "$F/cmd-pi-helper-ap-guard" \
  && ok "revert and guard get the UUID, not the name" || fail "$(cat "$F/cmd-pi-helper-ap-revert" "$F/cmd-pi-helper-ap-guard")"
grep -q "profile 'netplan-wlan0-example:net'" <<<"$out" && ok "name shown unescaped in messages" || fail "$out"
grep "^nmcli .*connection modify" "$F/calls" | grep -v -- "--temporary" >/dev/null && fail "a non-temporary modify ran" || ok "never modifies the saved profile"
r=$(grep -n 'pi-helper-ap-revert' "$F/calls" | head -1 | cut -d: -f1 || true)
g=$(grep -n 'pi-helper-ap-guard' "$F/calls" | head -1 | cut -d: -f1 || true)
p=$(grep -n 'pi-helper-ap-pin-' "$F/calls" | head -1 | cut -d: -f1 || true)
[ -n "$r" ] && [ -n "$g" ] && [ -n "$p" ] && [ "$r" -lt "$p" ] && [ "$g" -lt "$p" ] \
  && ok "revert and guard armed before the switch" || fail "order r=$r g=$g p=$p"
[ "$(cat "$F/current")" = "$KIT" ] && ok "Pi is on the target" || fail "on $(cat "$F/current")"

echo "after apply: check says pinned; re-apply is a no-op"
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "already pinned to $KIT" <<<"$out" && ok "pinned" || fail "exit $rc: $out"
grep -q "pin active (lock $KIT, revert timer armed)" <<<"$out" && ok "status shows lock and timer" || fail "$out"
: > "$F/calls"
set +e; run apply "$KIT" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 0 ] && [ ! -s "$F/calls" ] && ok "idempotent" || fail "exit $rc, ran: $(cat "$F/calls")"

echo "revert timer firing clears the lock and goes back to the usual AP"
fire pi-helper-ap-revert
[ -z "$(cat "$F/lock")" ] && [ "$(cat "$F/current")" = "$MB" ] && ok "unlocked, back on MB" || fail "lock=$(cat "$F/lock") on $(cat "$F/current")"
[ ! -e "$F/unit-pi-helper-ap-guard" ] && ok "guard stopped too" || fail "guard still armed"

echo "guard: needs two down checks in a row"
new_pi guard "$MB" "" 0
run apply "$KIT" >/dev/null 2>&1
echo "30 (disconnected)" > "$F/state"
fire pi-helper-ap-guard
[ "$(cat "$F/lock")" = "$KIT" ] && [ -e "$F/guard-down" ] && ok "first down check only marks it" || fail "lock=$(cat "$F/lock")"
echo "100 (connected)" > "$F/state"
fire pi-helper-ap-guard
[ ! -e "$F/guard-down" ] && [ "$(cat "$F/lock")" = "$KIT" ] && ok "a connected check resets it" || fail "not reset"
echo "30 (disconnected)" > "$F/state"
fire pi-helper-ap-guard; fire pi-helper-ap-guard
[ -z "$(cat "$F/lock")" ] && [ "$(cat "$F/current")" = "$MB" ] && ok "two down checks unlock and reconnect" || fail "lock=$(cat "$F/lock")"
[ ! -e "$F/unit-pi-helper-ap-guard" ] && [ ! -e "$F/unit-pi-helper-ap-revert" ] && ok "both timers stopped" || fail "timers left"

echo "a lock that fails to activate is cleared at once"
new_pi lockfail "$MB" "" 0
touch "$F/lock-fails"
set +e; run apply "$KIT" >/dev/null 2>&1; set -e
[ -z "$(cat "$F/lock")" ] && [ "$(cat "$F/current")" = "$MB" ] && ok "unlocked, back on MB" || fail "lock=$(cat "$F/lock") on $(cat "$F/current")"

echo "locked but not associated yet"
new_pi switching "$MB" "$KIT" 1
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 11 ] && grep -q "not associated with it yet" <<<"$out" && ok "exit 11" || fail "exit $rc: $out"

echo "an active pin's status ignores signal and scan visibility"
new_pi pinned-weak "$KIT" "$KIT" 1
echo 25 > "$F/ksig"
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "already pinned to $KIT" <<<"$out" && ok "pinned at 25% signal -> still pinned (0)" || fail "exit $rc: $out"
set +e; run apply "$KIT" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 0 ] && [ ! -s "$F/calls" ] && ok "re-apply on a weak pinned target is a no-op" || fail "exit $rc, ran: $(cat "$F/calls")"
new_pi switching-hidden "$MB" "$KIT" 1
touch "$F/target-hidden"
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 11 ] && grep -q "not associated with it yet" <<<"$out" && ok "locked, target not in scan -> switching (11)" || fail "exit $rc: $out"
[ ! -e "$F/scans" ] && ok "no rescan while a pin is associating" || fail "rescanned $(wc -l < "$F/scans") time(s)"

echo "a new lock needs connection.autoconnect-retries=0"
new_pi retries "$MB" "" 0
echo -1 > "$F/retries"
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "autoconnect-retries=-1, not 0; refusing" <<<"$out" && grep -q "write this temporary lock to disk" <<<"$out" \
  && ok "retries -1 -> refuses, says why" || fail "exit $rc: $out"
[ ! -e "$F/scans" ] && ok "refusal comes before any rescan" || fail "rescanned"
set +e; run apply "$KIT" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 1 ] && [ ! -s "$F/calls" ] && [ -z "$(cat "$F/lock")" ] && ok "apply with retries -1 changes nothing" || fail "exit $rc, ran: $(cat "$F/calls")"
new_pi retries-pinned "$KIT" "$KIT" 1
echo -1 > "$F/retries"
set +e; run check "$KIT" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 0 ] && ok "an existing pin is still reported as pinned" || fail "exit $rc"

echo "ending a lock checks the profile file on disk for a saved BSSID"
new_pi disk-clean "$MB" "" 0
run apply "$KIT" >/dev/null 2>&1
out=$(fire pi-helper-ap-revert 2>&1)
! grep -qi "warning\|note" <<<"$out" && [ -z "$(cat "$F/lock")" ] && ok "clean file: no warning" || fail "$out"
new_pi disk-saved "$MB" "" 0
run apply "$KIT" >/dev/null 2>&1
printf '[wifi]\nssid=example\nbssid=%s\n' "$KIT" > "$F/profile"
out=$(fire pi-helper-ap-revert 2>&1)
grep -q "WARNING: $F/profile has a bssid= line" <<<"$out" && ok "saved bssid= -> warning naming the file" || fail "$out"
[ -z "$(cat "$F/lock")" ] && [ "$(cat "$F/current")" = "$MB" ] && ok "still unlocks and reconnects" || fail "lock=$(cat "$F/lock")"
new_pi disk-list "$MB" "" 0
run apply "$KIT" >/dev/null 2>&1
touch "$F/no-filename"
printf 'bssid=%s\n' "$KIT" > "$F/profile"
out=$(fire pi-helper-ap-revert 2>&1)
grep -q "WARNING: $F/profile" <<<"$out" && ok "no GENERAL.FILENAME -> found via the connection list" || fail "$out"
new_pi disk-nofield "$MB" "" 0
run apply "$KIT" >/dev/null 2>&1
touch "$F/no-filename" "$F/no-list-filename"
out=$(fire pi-helper-ap-revert 2>&1)
grep -q "note: no file name for profile $UUID" <<<"$out" && [ -z "$(cat "$F/lock")" ] \
  && ok "file name unavailable -> skipped with a note, still unlocks" || fail "$out"

echo "target only found by a fresh scan"
new_pi rescan "$MB" "" 0
touch "$F/target-hidden"
set +e; out=$(run check "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && [ "$(wc -l < "$F/scans" | tr -d ' ')" = 1 ] && ok "found after one rescan" || fail "exit $rc: $out"

echo "refusals"
new_pi missing "$MB" "" 0
set +e; out=$(run apply "AA:BB:CC:DD:EE:FF" 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "not in wlan0's scan list" <<<"$out" && [ ! -s "$F/calls" ] && ok "target not visible" || fail "exit $rc: $out"
new_pi weak "$MB" "" 0
set +e; out=$(run apply "$FAR" 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "too weak" <<<"$out" && ok "target too weak" || fail "exit $rc: $out"
new_pi down "" "" 0 "--"
set +e; out=$(run apply "$KIT" 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "no active connection" <<<"$out" && ok "wlan0 not connected" || fail "exit $rc: $out"

echo "status only (the --undo pre-check)"
new_pi st1 "$KIT" "$KIT" 1
set +e; run check "" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 10 ] && ok "lock + timer -> 10" || fail "exit $rc"
new_pi st2 "$MB" "" 1
set +e; run check "" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 10 ] && ok "leftover timer alone counts as active" || fail "exit $rc"
new_pi st3 "$MB" "" 0
set +e; run check "" >/dev/null 2>&1; rc=$?; set -e
[ "$rc" = 0 ] && ok "nothing active -> 0" || fail "exit $rc"

echo "undo"
new_pi undo "$KIT" "$KIT" 1
touch "$F/unit-pi-helper-ap-guard"
set +e; out=$(run undo 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && [ -z "$(cat "$F/lock")" ] && [ "$(cat "$F/current")" = "$MB" ] && ok "unlocked, back on MB" || fail "exit $rc: $out"
[ ! -e "$F/unit-pi-helper-ap-guard" ] && [ ! -e "$F/unit-pi-helper-ap-revert" ] && ok "both timers stopped" || fail "timers left"
new_pi undo-none "$MB" "" 0
set +e; out=$(run undo 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "nothing to undo" <<<"$out" && [ ! -s "$F/calls" ] && ok "undo with nothing active is a no-op" || fail "exit $rc: $out"

echo "wrapper: arguments (no SSH reached)"
expect2() { set +e; "$SCRIPT" "$@" >/dev/null 2>&1; local rc=$?; set -e; [ "$rc" = 2 ] && ok "rejects: $*" || fail "exit $rc for: $*"; }
expect2
expect2 host
expect2 host not-a-bssid
expect2 --undo host "$KIT"
expect2 --minutes abc host "$KIT"
expect2 --minutes 0 host "$KIT"
expect2 --minutes 721 host "$KIT"
expect2 --bogus host "$KIT"
expect2 host "$KIT" extra

echo "wrapper end to end (stub ssh runs the remote half)"
new_pi e2e "$MB" "" 0
touch "$F/die-after-apply"
set +e; out=$(wrap --yes pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "v pi-a is locked to $KIT" <<<"$out" && ok "locks even though the apply session dies (255)" || fail "exit $rc: $out"
[ "$(cat "$F/current")" = "$KIT" ] && ok "fake Pi is on the target" || fail "on $(cat "$F/current")"

new_pi e2e-undo "$KIT" "$KIT" 1
set +e; out=$(wrap --yes --undo pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "v unlocked" <<<"$out" && [ "$(cat "$F/current")" = "$MB" ] && ok "undo end to end" || fail "exit $rc: $out"

new_pi e2e-fail "$MB" "" 0
touch "$F/lock-fails"
set +e; out=$(wrap --yes pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "is not on $KIT" <<<"$out" && [ "$(cat "$F/current")" = "$MB" ] && [ -z "$(cat "$F/lock")" ] \
  && ok "a failed lock is cleared and reported" || fail "exit $rc: $out"

new_pi e2e-abort "$MB" "" 0
set +e; out=$(printf 'n\n' | wrap pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "aborted, nothing changed" <<<"$out" && [ ! -s "$F/calls" ] && ok "answering no changes nothing" || fail "exit $rc: $out"

echo "wrapper: a slow unpin is waited for, not reported as still locked"
new_pi e2e-undo-slow "$KIT" "$KIT" 1
touch "$F/slow-unpin"
set +e; out=$(wrap --yes --undo pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "lock still active, unlocking" <<<"$out" && grep -q "v unlocked" <<<"$out" \
  && ok "undo waits through a check that still sees the lock" || fail "exit $rc: $out"

echo "wrapper: re-applying over a lock that is still switching says the timer restarts"
new_pi e2e-reapply "$MB" "$KIT" 1
set +e; out=$(wrap --yes pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
grep -q "note: re-applying restarts the revert timer: the lock will last the full 60 min from now" <<<"$out" \
  && ok "rc 11 -> note about the restarted timer" || fail "exit $rc: $out"

echo "wrapper: --undo only reports success when a check confirms it"
new_pi e2e-undo-lost "$KIT" "$KIT" 1
touch "$F/unreachable-after-apply"
set +e; out=$(wrap --yes --undo pi-a 2>&1); rc=$?; set -e
[ "$rc" != 0 ] && grep -q "could not confirm that the lock ended" <<<"$out" && ! grep -q "v unlocked" <<<"$out" \
  && ok "Pi unreachable after undo (255) -> could not confirm, non-zero" || fail "exit $rc: $out"
new_pi e2e-undo-down "$KIT" "$KIT" 1
touch "$F/down-after-apply"
set +e; out=$(wrap --yes --undo pi-a 2>&1); rc=$?; set -e
[ "$rc" != 0 ] && grep -q "could not confirm" <<<"$out" && ! grep -q "v unlocked" <<<"$out" \
  && ok "check refuses after undo (1) -> could not confirm, non-zero" || fail "exit $rc: $out"

echo "wrapper: no terminal to answer the prompt"
new_pi e2e-eof "$MB" "" 0
set +e; out=$(wrap pi-a 02:00:00:00:00:0a </dev/null 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "aborted, nothing changed" <<<"$out" && [ ! -s "$F/calls" ] && ok "stdin at EOF -> aborted, nothing changed" || fail "exit $rc: $out"
new_pi e2e-eof-undo "$KIT" "$KIT" 1
set +e; out=$(wrap --undo pi-a </dev/null 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "aborted, nothing changed" <<<"$out" && [ "$(cat "$F/lock")" = "$KIT" ] && ok "--undo with stdin at EOF -> aborted" || fail "exit $rc: $out"

echo "wrapper: ssh dying after a complete report"
SB="$WORK/sshstub"; mkdir -p "$SB"
cat > "$SB/ssh" <<'EOF'
#!/usr/bin/env bash
cat >/dev/null
echo "pi-a: profile 'p', on AP 02:00:00:00:00:01"
echo "pi-a: target 02:00:00:00:00:0A is on channel 11 at signal 54%"
echo "pi-a: would arm a 60-minute revert timer and a disconnect guard, then lock 'p' to 02:00:00:00:00:0A"
echo "Timeout, server pi-a not responding." >&2
exit 255
EOF
chmod +x "$SB/ssh"
set +e; out=$(PATH="$SB:$PATH" "$SCRIPT" --check pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "using its report" <<<"$out" && ok "complete report + 255 -> trusted" || fail "exit $rc: $out"
cat > "$SB/ssh" <<'EOF'
#!/usr/bin/env bash
cat >/dev/null
echo "ssh: connect to host pi-a port 22: Operation timed out" >&2
exit 255
EOF
set +e; out=$(PATH="$SB:$PATH" "$SCRIPT" --check pi-a 02:00:00:00:00:0a 2>&1); rc=$?; set -e
[ "$rc" = 255 ] && grep -q "check failed" <<<"$out" && ok "no report + 255 -> fails" || fail "exit $rc: $out"

cat > "$SB/ssh" <<'EOF'
#!/usr/bin/env bash
cat >/dev/null
echo "pi-a: profile 'p', on AP 02:00:00:00:00:01"
echo "pi-a: no pin active"
exit 255
EOF
set +e; out=$(PATH="$SB:$PATH" "$SCRIPT" --check --undo pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "nothing to undo" <<<"$out" && ok "complete 'no pin active' report + 255 -> trusted" || fail "exit $rc: $out"

echo
echo "$PASS passed, $FAIL failed"
[ "$FAIL" = 0 ]
