#!/usr/bin/env bash
# Tests for enable-persistent-journal.sh: runs its remote half locally against
# a scratch root with stubbed systemd tools, and the wrapper end to end with a
# stub ssh that runs the remote command locally. Needs no Pi and no sudo.
#
#   deploy/test-enable-persistent-journal.sh

set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT="$HERE/enable-persistent-journal.sh"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# Pull the remote half out of the script, exactly as it is shipped.
sed -n "/<<'REMOTE_EOF'/,/^REMOTE_EOF\$/p" "$SCRIPT" | sed '1d;$d' > "$WORK/remote.sh"
[ -s "$WORK/remote.sh" ] || { echo "could not extract remote script"; exit 1; }

PASS=0
FAIL=0
ok()   { PASS=$((PASS + 1)); echo "  ok   $1"; }
fail() { FAIL=$((FAIL + 1)); echo "  FAIL $1"; }

MID=0123456789abcdef0123456789abcdef

# Stubs. systemd-analyze emulates cat-config: drop-ins from /usr/lib and /etc
# merged by file name (/etc wins), in name order, after the main file.
# Changing calls are logged to $1/calls; read-only journalctl queries are not.
# Knobs (files in the case dir): tmpfiles-fails = systemd-tmpfiles exits 1;
# journald-broken = the restart doesn't make journald write to /var/log/journal;
# header = what `journalctl --header` prints.
make_stubs() {
  local c="$1" bin="$1/bin" root="$1/root"
  mkdir -p "$bin"
  cat > "$bin/systemd-analyze" <<EOF
#!/usr/bin/env bash
cat "$root/etc/systemd/journald.conf" 2>/dev/null || true
for name in \$( (ls "$root/usr/lib/systemd/journald.conf.d" "$root/etc/systemd/journald.conf.d" 2>/dev/null) | grep '\.conf\$' | sort -u); do
  if [ -f "$root/etc/systemd/journald.conf.d/\$name" ]; then cat "$root/etc/systemd/journald.conf.d/\$name"
  else cat "$root/usr/lib/systemd/journald.conf.d/\$name"; fi
done
EOF
  cat > "$bin/systemctl" <<EOF
#!/usr/bin/env bash
echo "systemctl \$*" >> "$c/calls"
EOF
  cat > "$bin/systemd-tmpfiles" <<EOF
#!/usr/bin/env bash
echo "systemd-tmpfiles \$*" >> "$c/calls"
if [ -e "$c/tmpfiles-fails" ]; then echo "Failed to set ACL on /var/log/journal" >&2; exit 1; fi
EOF
  cat > "$bin/journalctl" <<EOF
#!/usr/bin/env bash
case "\$1" in
  --header) cat "$c/header" 2>/dev/null; exit 0 ;;
  --disk-usage) echo "Archived and active journals take up 8.0M in the file system."; exit 0 ;;
esac
echo "journalctl \$*" >> "$c/calls"
# A working journald, persistent and restarted, writes its files on flush.
if [ "\$1" = --flush ] && [ ! -e "$c/journald-broken" ] && [ -d "$root/var/log/journal" ]; then
  mkdir -p "$root/var/log/journal/$MID"; touch "$root/var/log/journal/$MID/system.journal"
fi
EOF
  # ssh: runs the remote command locally. Like real ssh, without -n it reads
  # (and so swallows) all of the local stdin; with -t stdin is the terminal.
  cat > "$bin/ssh" <<EOF
#!/usr/bin/env bash
cmd="\${@: -1}"; cmd="\${cmd//mktemp \/tmp\//mktemp $c/tmp/}"
n=0; t=0
for a in "\$@"; do case "\$a" in -n) n=1 ;; -t) t=1 ;; esac; done
echo "ssh n=\$n t=\$t" >> "$c/ssh-calls"
export PATH="$bin:\$PATH" ROOT="$root" SUDO=""
if [ "\$n" = 1 ]; then bash -c "\$cmd" </dev/null
elif [ "\$t" = 1 ]; then bash -c "\$cmd"
else in=\$(cat); printf '%s\n' "\$in" | bash -c "\$cmd"; fi
EOF
  chmod +x "$bin"/*
  mkdir -p "$c/tmp"
}

new_case() { # $1 = name; sets C (case dir) with a Raspberry Pi OS-like root
  C="$WORK/$1"
  mkdir -p "$C/root/usr/lib/systemd/journald.conf.d" "$C/root/etc/systemd" "$C/root/var/log"
  printf '[Journal]\n#Storage=auto\n' > "$C/root/etc/systemd/journald.conf"
  printf '[Journal]\nStorage=volatile\n' > "$C/root/usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf"
  echo "$MID" > "$C/root/etc/machine-id"
  make_stubs "$C"
}
journal_active() { # journald writing to the case's /var/log/journal
  mkdir -p "$C/root/var/log/journal/$MID"; touch "$C/root/var/log/journal/$MID/system.journal"
}
persistent_dropin() {
  mkdir -p "$C/root/etc/systemd/journald.conf.d"
  printf '[Journal]\nStorage=persistent\n' > "$C/root/etc/systemd/journald.conf.d/persistent.conf"
}

run() { # $1 = mode; prints output, returns exit code
  PATH="$C/bin:$PATH" ROOT="$C/root" SUDO="" MODE="$1" bash "$WORK/remote.sh"
}
line() { grep -n -- "$1" "$C/calls" | head -1 | cut -d: -f1 || true; }

echo "volatile (Raspberry Pi OS default), check mode"
new_case volatile-check
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "exit 10 = change needed" || fail "exit $rc, want 10: $out"
grep -q "Storage=volatile" <<<"$out" && ok "reports current setting" || fail "no current setting: $out"
[ ! -e "$C/root/etc/systemd/journald.conf.d" ] && ok "check changed nothing" || fail "check wrote files"
[ ! -e "$C/calls" ] && ok "check ran no systemctl" || fail "check ran: $(cat "$C/calls")"

echo "volatile, apply"
new_case volatile-apply
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "apply succeeds" || fail "exit $rc: $out"
grep -qx "Storage=persistent" "$C/root/etc/systemd/journald.conf.d/90-pi-helper-persistent.conf" \
  && ok "drop-in written" || fail "drop-in missing"
[ -d "$C/root/var/log/journal" ] && ok "journal dir created" || fail "no journal dir"
grep -qx "systemd-tmpfiles --create --prefix /var/log/journal" "$C/calls" && ok "tmpfiles ran for /var/log/journal" || fail "$(cat "$C/calls")"
tl=$(line "systemd-tmpfiles"); rl=$(line "systemctl restart systemd-journald"); fl=$(line "journalctl --flush")
[ -n "$tl" ] && [ -n "$rl" ] && [ -n "$fl" ] && [ "$tl" -lt "$rl" ] && [ "$rl" -lt "$fl" ] \
  && ok "order: tmpfiles -> restart -> flush" || fail "order tmpfiles=$tl restart=$rl flush=$fl"
grep -q "now persistent" <<<"$out" && ok "verified after change" || fail "no verification: $out"
! grep -q "WARNING" <<<"$out" && ok "no tmpfiles warning when it works" || fail "$out"
[ ! -e "$C/root/etc/systemd/journald.conf.d/90-pi-helper-persistent.conf.tmp" ] && ok "no temp file left" || fail "temp file left"

echo "re-run after apply is a no-op"
: > "$C/calls"
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "already persistent" <<<"$out" && ok "idempotent" || fail "exit $rc: $out"
[ ! -s "$C/calls" ] && ok "no restart on re-run" || fail "re-run ran: $(cat "$C/calls")"

echo "configured persistent and journald writing there"
new_case other-dropin
persistent_dropin; journal_active
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "already persistent" <<<"$out" && ok "detected via journal files" || fail "exit $rc: $out"
new_case header-only
persistent_dropin
mkdir -p "$C/root/var/log/journal"
rm "$C/root/etc/machine-id"
printf 'File path: /var/log/journal/%s/system.journal\nState: ONLINE\n' "$MID" > "$C/header"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "already persistent" <<<"$out" && ok "detected via journalctl --header" || fail "exit $rc: $out"
new_case header-offline
persistent_dropin
rm "$C/root/etc/machine-id"
printf 'File path: /var/log/journal/%s/system.journal\nState: OFFLINE\nFile path: /run/log/journal/%s/system.journal\nState: ONLINE\n' "$MID" "$MID" > "$C/header"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "an offline /var journal in --header doesn't count" || fail "exit $rc: $out"

echo "leftover or archived files don't count as persistent"
new_case archived-only
persistent_dropin
mkdir -p "$C/root/var/log/journal/$MID"; touch "$C/root/var/log/journal/$MID/system@0001-0002.journal"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "only archived files -> not active (10)" || fail "exit $rc: $out"
new_case leftover
persistent_dropin; journal_active
mkdir -p "$C/root/run/log/journal/$MID"; touch "$C/root/run/log/journal/$MID/system.journal"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "/var file left over while /run is the live journal -> not active (10)" || fail "exit $rc: $out"

echo "configured persistent but journald not writing there (never restarted)"
new_case not-active
persistent_dropin
echo "File path: /run/log/journal/$MID/system.journal" > "$C/header"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && grep -q "not writing to" <<<"$out" && ok "check: needs restart and flush (10)" || fail "exit $rc: $out"
[ ! -e "$C/calls" ] && ok "check changed nothing" || fail "ran: $(cat "$C/calls")"
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "now persistent" <<<"$out" && ok "apply restarts, flushes and verifies" || fail "exit $rc: $out"
grep -q "systemctl restart systemd-journald" "$C/calls" && grep -q "journalctl --flush" "$C/calls" \
  && ok "restart and flush ran" || fail "$(cat "$C/calls")"
[ ! -e "$C/root/etc/systemd/journald.conf.d/90-pi-helper-persistent.conf" ] && ok "no second drop-in written" || fail "wrote our drop-in"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "then nothing to do" || fail "exit $rc: $out"

echo "restart that doesn't take effect is caught"
new_case broken
touch "$C/journald-broken"
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "still not writing to" <<<"$out" && ok "fails loudly" || fail "exit $rc: $out"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && grep -q "configured persistent, but journald is not writing" <<<"$out" \
  && ok "re-check says configured but not active, not 'nothing to do'" || fail "exit $rc: $out"

echo "an earlier-sorting volatile drop-in in /etc does not fool it"
new_case etc-volatile
mkdir -p "$C/root/etc/systemd/journald.conf.d"
printf '[Journal]\nStorage=persistent\n' > "$C/root/etc/systemd/journald.conf.d/10-persistent.conf"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && ok "40-rpi-volatile still wins over 10-*, change needed" || fail "exit $rc: $out"

echo "Storage=auto with /var/log/journal present"
new_case auto
rm "$C/root/usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf"
journal_active
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "auto + journal dir + journal files counts as persistent" || fail "exit $rc: $out"
new_case auto-empty
rm "$C/root/usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf"
mkdir -p "$C/root/var/log/journal"
set +e; out=$(run check 2>&1); rc=$?; set -e
[ "$rc" = 10 ] && grep -q "not writing to" <<<"$out" && ok "auto + empty journal dir -> needs restart" || fail "exit $rc: $out"

echo "verification catches a drop-in that does not take effect"
new_case overridden
mkdir -p "$C/root/etc/systemd/journald.conf.d"
printf '[Journal]\nStorage=volatile\n' > "$C/root/etc/systemd/journald.conf.d/99-local.conf"
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "still 'volatile'" <<<"$out" && ok "fails loudly" || fail "exit $rc: $out"

echo "systemd-tmpfiles failing is reported, not hidden"
new_case tmpfiles
touch "$C/tmpfiles-fails"
set +e; out=$(run apply 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "apply still completes" || fail "exit $rc: $out"
grep -q "WARNING: systemd-tmpfiles failed" <<<"$out" && grep -q "adm users may not be able to read" <<<"$out" \
  && ok "warns about group and ACLs" || fail "$out"
grep -q "Failed to set ACL" <<<"$out" && ok "tmpfiles' own error is shown" || fail "$out"
grep -q "systemctl restart systemd-journald" "$C/calls" && ok "restart still ran" || fail "$(cat "$C/calls")"

echo "wrapper: usage and bad options"
set +e; out=$("$SCRIPT" 2>&1); rc=$?; set -e
[ "$rc" = 2 ] && grep -q "Usage" <<<"$out" && ok "no host -> usage, exit 2" || fail "exit $rc"
set +e; out=$("$SCRIPT" --bogus host 2>&1); rc=$?; set -e
[ "$rc" = 2 ] && ok "unknown option rejected" || fail "exit $rc"

echo "wrapper end to end (stub ssh)"
wrap() { PATH="$C/bin:$PATH" "$SCRIPT" "$@"; }
new_case e2e-piped
set +e; out=$(printf 'y\n' | wrap pi-a 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "now persistent" <<<"$out" && ok "a piped 'y' reaches the prompt (check ssh leaves stdin alone)" || fail "exit $rc: $out"
grep -q "n=0 t=0" "$C/ssh-calls" && [ "$(grep -c "n=0 t=0" "$C/ssh-calls")" = 1 ] \
  && ok "only the upload ssh reads stdin" || fail "$(cat "$C/ssh-calls")"
[ -z "$(ls "$C/tmp")" ] && ok "remote temp file removed" || fail "left: $(ls "$C/tmp")"
new_case e2e-eof
set +e; out=$(wrap pi-a </dev/null 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "aborted, nothing changed" <<<"$out" && ok "stdin at EOF -> aborted, nothing changed" || fail "exit $rc: $out"
[ ! -e "$C/root/etc/systemd/journald.conf.d" ] && [ ! -e "$C/calls" ] && ok "...and nothing changed" || fail "changed something"
new_case e2e-check
set +e; out=$(wrap --check pi-a </dev/null 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "nothing changed" <<<"$out" && [ ! -e "$C/calls" ] && ok "--check end to end changes nothing" || fail "exit $rc: $out"

echo
echo "$PASS passed, $FAIL failed"
[ "$FAIL" = 0 ]
