#!/usr/bin/env bash
# Tests for disable-bluetooth.sh against a fake Pi: stub systemctl keeps each
# unit's enabled/active state in files, a scratch tree stands in for
# /sys/class/rfkill, and stub ssh runs the remote command locally. Needs no Pi
# and no sudo.
#
#   bash deploy/test-disable-bluetooth.sh

# ok and fail always succeed, so "A && ok || fail" is a safe if/else here.
# shellcheck disable=SC2015
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT="$HERE/disable-bluetooth.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

PASS=0
FAIL=0
ok()   { PASS=$((PASS + 1)); echo "  ok   $1"; }
fail() { FAIL=$((FAIL + 1)); echo "  FAIL $1"; }

# new_pi NAME "unit=enabled/active ..." "rfkillN=type:soft ..."
# Knobs (files in $F): stuck-UNIT = systemctl disable/enable "succeeds" but
# changes nothing.
new_pi() {
  F="$WORK/$1"; mkdir -p "$F/bin" "$F/units" "$F/sys/class/rfkill" "$F/tmp"; : > "$F/calls"
  local spec
  for spec in $2; do echo "${spec#*=}" > "$F/units/${spec%%=*}"; done
  for spec in $3; do
    local d="$F/sys/class/rfkill/${spec%%=*}" v="${spec#*=}"
    mkdir -p "$d"; echo "${v%%:*}" > "$d/type"; echo "${v##*:}" > "$d/soft"; echo "hci0" > "$d/name"
  done
  cat > "$F/bin/systemctl" <<EOF
#!/usr/bin/env bash
u="\${@: -1}"; f="$F/units/\$u"
case "\$1" in
  cat) [ -e "\$f" ] ;;
  is-enabled) [ -e "\$f" ] || exit 1; s=\$(cut -d/ -f1 "\$f"); echo "\$s"; [ "\$s" = enabled ] ;;
  is-active) [ -e "\$f" ] || { echo inactive; exit 3; }; s=\$(cut -d/ -f2 "\$f"); echo "\$s"; [ "\$s" = active ] ;;
  disable|enable)
    echo "systemctl \$*" >> "$F/calls"
    [ -e "\$f" ] || { echo "Unit \$u not found" >&2; exit 5; }
    [ -e "$F/stuck-\$u" ] && exit 0
    if [ "\$1" = disable ]; then echo disabled/inactive > "\$f"; else echo enabled/active > "\$f"; fi ;;
  *) echo "systemctl \$*" >> "$F/calls" ;;
esac
EOF
  cat > "$F/bin/tee" <<EOF
#!/usr/bin/env bash
echo "tee \$*" >> "$F/calls"
cat > "\$1"
EOF
  cat > "$F/bin/hostname" <<EOF
#!/usr/bin/env bash
echo $1
EOF
  # ssh: runs the remote command locally. Like real ssh, without -n it reads
  # the local stdin; with -t stdin is the terminal.
  cat > "$F/bin/ssh" <<EOF
#!/usr/bin/env bash
cmd="\${@: -1}"; cmd="\${cmd//mktemp \/tmp\//mktemp $F/tmp/}"
n=0; t=0
for a in "\$@"; do case "\$a" in -n) n=1 ;; -t) t=1 ;; esac; done
echo "ssh n=\$n t=\$t" >> "$F/ssh-calls"
export PATH="$F/bin:\$PATH" SYSFS="$F/sys" SUDO=""
if [ "\$n" = 1 ]; then bash -c "\$cmd" </dev/null; else bash -c "\$cmd"; fi
EOF
  chmod +x "$F/bin"/*
}

run() { # NAME ARGS... ; output in $OUT, status in $RC
  local name="$1"; shift
  RC=0
  OUT=$(PATH="$WORK/$name/bin:$PATH" bash "$SCRIPT" "$@" pi@fake 2>&1 </dev/null) || RC=$?
}
run_yes_stdin() { # NAME ANSWER ARGS...
  local name="$1" answer="$2"; shift 2
  RC=0
  OUT=$(printf '%s\n' "$answer" | PATH="$WORK/$name/bin:$PATH" bash "$SCRIPT" "$@" pi@fake 2>&1) || RC=$?
}
units_of() { cat "$WORK/$1/units/$2"; }
soft_of() { cat "$WORK/$1/sys/class/rfkill/$2/soft"; }
has() { grep -q -- "$2" <<<"$1"; }

echo "== check mode changes nothing"
new_pi a "bluetooth.service=enabled/active" "rfkill0=bluetooth:0 rfkill1=wlan:0"
run a --check
[ "$RC" = 0 ] && has "$OUT" "would stop and disable bluetooth.service" && has "$OUT" "would soft-block rfkill0" \
  && has "$OUT" "nothing changed" && ok "reports the plan, exit 0" || fail "check: rc=$RC $OUT"
[ "$(units_of a bluetooth.service)" = enabled/active ] && [ "$(soft_of a rfkill0)" = 0 ] && [ ! -s "$WORK/a/calls" ] \
  && ok "no unit or rfkill change" || fail "check changed something: $(cat "$WORK/a/calls")"
has "$OUT" "rfkill1" && fail "check looked at the wlan switch" || ok "wlan rfkill ignored"

echo "== apply with --yes"
run a --yes
[ "$RC" = 0 ] && has "$OUT" "v Bluetooth is off" && ok "applied" || fail "apply: rc=$RC $OUT"
[ "$(units_of a bluetooth.service)" = disabled/inactive ] && ok "bluetooth.service disabled and stopped" || fail "unit: $(units_of a bluetooth.service)"
[ "$(soft_of a rfkill0)" = 1 ] && ok "rfkill0 soft-blocked" || fail "rfkill0 soft=$(soft_of a rfkill0)"
[ "$(soft_of a rfkill1)" = 0 ] && ok "wlan rfkill untouched" || fail "wlan switch was blocked"
grep -q 'ssh n=0 t=1' "$WORK/a/ssh-calls" && ok "apply ran with a terminal (for sudo)" || fail "apply ssh: $(cat "$WORK/a/ssh-calls")"
has "$(cat "$WORK/a/calls")" "systemctl disable --now bluetooth.service" && ok "used disable --now" || fail "calls: $(cat "$WORK/a/calls")"
has "$(cat "$WORK/a/calls")" "hciuart" && fail "touched a missing hciuart" || ok "missing hciuart left alone"

echo "== re-run is a no-op"
: > "$WORK/a/calls"
run a --yes
[ "$RC" = 0 ] && has "$OUT" "already off, nothing to do" && [ ! -s "$WORK/a/calls" ] && ok "idempotent" || fail "rerun: rc=$RC $OUT $(cat "$WORK/a/calls")"

echo "== hciuart present; already-blocked switch"
new_pi b "bluetooth.service=enabled/active hciuart.service=enabled/inactive" "rfkill0=bluetooth:1"
run b --yes
[ "$RC" = 0 ] && [ "$(units_of b hciuart.service)" = disabled/inactive ] && [ "$(units_of b bluetooth.service)" = disabled/inactive ] \
  && ok "both units disabled" || fail "b: rc=$RC $OUT"
has "$(cat "$WORK/b/calls")" "tee" && fail "re-blocked an already blocked switch" || ok "blocked switch not rewritten"

echo "== masked service counts as off"
new_pi m "bluetooth.service=masked/inactive" ""
run m --check
[ "$RC" = 0 ] && has "$OUT" "already off" && has "$OUT" "no Bluetooth rfkill switch" && ok "masked + no switch = off" || fail "masked: rc=$RC $OUT"

echo "== no Bluetooth at all"
new_pi n "" ""
run n --yes
[ "$RC" = 0 ] && has "$OUT" "already off" && ok "nothing installed = nothing to do" || fail "none: rc=$RC $OUT"

echo "== the prompt"
new_pi p "bluetooth.service=enabled/active" "rfkill0=bluetooth:0"
run p
[ "$RC" = 1 ] && has "$OUT" "aborted, nothing changed" && [ "$(units_of p bluetooth.service)" = enabled/active ] \
  && ok "EOF on the prompt aborts" || fail "eof: rc=$RC $OUT"
run_yes_stdin p n
[ "$RC" = 1 ] && [ "$(units_of p bluetooth.service)" = enabled/active ] && ok "'n' aborts" || fail "n: rc=$RC"
run_yes_stdin p y
[ "$RC" = 0 ] && [ "$(units_of p bluetooth.service)" = disabled/inactive ] && ok "'y' applies" || fail "y: rc=$RC $OUT"
grep -q 'ssh n=1 t=0' "$WORK/p/ssh-calls" && ok "check session doesn't read stdin" || fail "check ssh: $(cat "$WORK/p/ssh-calls")"

echo "== a change that doesn't stick fails loudly"
new_pi s "bluetooth.service=enabled/active" "rfkill0=bluetooth:0"
touch "$WORK/s/stuck-bluetooth.service"
run s --yes
[ "$RC" = 1 ] && has "$OUT" "x Bluetooth is still not off" && ok "verified after apply" || fail "stuck: rc=$RC $OUT"

echo "== undo"
run a --undo --check
[ "$RC" = 0 ] && has "$OUT" "would enable and start bluetooth.service" && has "$OUT" "would unblock rfkill0" \
  && [ "$(units_of a bluetooth.service)" = disabled/inactive ] && ok "undo --check plans, changes nothing" || fail "undo check: rc=$RC $OUT"
run a --undo --yes
[ "$RC" = 0 ] && [ "$(units_of a bluetooth.service)" = enabled/active ] && [ "$(soft_of a rfkill0)" = 0 ] \
  && has "$OUT" "v Bluetooth is on" && ok "undo restores" || fail "undo: rc=$RC $OUT"
run a --undo --yes
[ "$RC" = 0 ] && has "$OUT" "already on" && ok "undo is idempotent" || fail "undo rerun: rc=$RC $OUT"

echo "== arguments"
RC=0; OUT=$(bash "$SCRIPT" 2>&1) || RC=$?
[ "$RC" = 2 ] && ok "no host: usage, exit 2" || fail "no host: rc=$RC"
RC=0; OUT=$(bash "$SCRIPT" --bogus pi@x 2>&1) || RC=$?
[ "$RC" = 2 ] && ok "unknown option: exit 2" || fail "bogus: rc=$RC"
RC=0; OUT=$(bash "$SCRIPT" a@x b@y 2>&1) || RC=$?
[ "$RC" = 2 ] && ok "two hosts: exit 2" || fail "two hosts: rc=$RC"

echo
echo "$PASS passed, $FAIL failed"
[ "$FAIL" = 0 ]
