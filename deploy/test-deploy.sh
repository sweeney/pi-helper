#!/usr/bin/env bash
# Tests for deploy.sh against a fake Pi: a scratch directory stands in for the
# remote filesystem, and stub ssh, rsync, go, sudo, systemctl and journalctl
# play the remote side. No network, no Pi.
#
#   bash deploy/test-deploy.sh
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
PASS=0 FAILS=0
ok() { PASS=$((PASS + 1)); echo "  ok   $*"; }
fail() { FAILS=$((FAILS + 1)); echo "  FAIL $*"; }

# new_pi NAME: a fresh fake Pi with one installed version, plus stubs.
# Knobs (files in $F):
#   fail-uploads  N  -> the first N rsync tries send half the remaining bytes, then exit 30
#   corrupt-once     -> the first complete upload arrives corrupted
#   no-rsync         -> the Pi has no rsync
#   ssh-flaky N      -> the first N plain ssh connections fail with 255
#   no-start         -> the service doesn't come up after a restart
#   leave-server     -> each failed rsync try leaves its "server end" running,
#                       holding the .part open, as a stalled link does
new_pi() {
  F="$WORK/$1"
  mkdir -p "$F/bin" "$F/opt" "$F/run" "$F/src"
  printf '#!/bin/sh\necho "pi-helper version old"\n' > "$F/opt/pi-helper-old"
  chmod 755 "$F/opt/pi-helper-old"
  ln -s "$F/opt/pi-helper-old" "$F/opt/pi-helper"
  echo "NETWORK_STATUS=connected" > "$F/run/pi-helper.env"
  : > "$F/calls"

  # go build: writes a fake binary that reports the version it was built with.
  cat > "$F/bin/go" <<'EOF'
#!/usr/bin/env bash
ver=""; out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -ldflags) ver="${2##*main.version=}"; shift ;;
    -o) out="$2"; shift ;;
  esac
  shift
done
mkdir -p "$(dirname "$out")"
{ printf '#!/bin/sh\necho "pi-helper version %s"\nexit 0\n' "$ver"; head -c 200000 /dev/zero | tr '\0' 'x'; echo; } > "$out"
EOF

  # ssh: runs the command locally, with the fake Pi's stubs first on PATH.
  cat > "$F/bin/ssh" <<EOF
#!/usr/bin/env bash
echo "ssh \${*: -1}" >> "$F/calls"
if [ -e "$F/ssh-flaky" ]; then
  n=\$(cat "$F/ssh-flaky")
  if [ "\$n" -gt 0 ]; then echo \$((n - 1)) > "$F/ssh-flaky"; echo "ssh: connect timed out" >&2; exit 255; fi
fi
cmd="\${*: -1}"
PATH="$F/bin:\$PATH" bash -c "\$cmd"
EOF

  # rsync SRC HOST:DEST, honouring --append (resume from what's there). Like
# macOS's openrsync, it rejects options newer than rsync 2.6.9 offers.
  cat > "$F/bin/rsync" <<EOF
#!/usr/bin/env bash
src="\${@: -2:1}"; dest="\${@: -1}"; dest="\${dest#*:}"
for a in "\$@"; do
  case "\$a" in
    --append-verify|--info=*|--mkpath) echo "rsync: unrecognized option \\\`\$a'" >&2; echo "usage: rsync [-0468...]" >&2; exit 1 ;;
  esac
done
grep -q -- '--partial' <<<"\$*" && grep -qw -- '--append' <<<"\$*" || { echo "test: deploy.sh must use --partial --append" >&2; exit 99; }
total=\$(wc -c < "\$src" | tr -d ' '); have=0
[ -e "\$dest" ] && have=\$(wc -c < "\$dest" | tr -d ' ')
echo "rsync have=\$have total=\$total" >> "$F/calls"
if [ -e "$F/fail-uploads" ] && [ "\$(cat "$F/fail-uploads")" -gt 0 ]; then
  echo \$((\$(cat "$F/fail-uploads") - 1)) > "$F/fail-uploads"
  half=\$(( have + (total - have) / 2 ))
  head -c "\$half" "\$src" > "\$dest"
  if [ -e "$F/leave-server" ]; then
    # Detached, so it outlives this stub and holds the .part open.
    nohup bash -c 'exec 3>>"\$1"; exec -a "rsync --server --append --partial -z . \$1" /bin/sleep 300' _ "\$dest" >/dev/null 2>&1 &
    echo \$! >> "$F/servers"
  fi
  echo "rsync: timeout in data send/receive" >&2
  exit 30
fi
cp "\$src" "\$dest"
if [ -e "$F/corrupt-once" ]; then rm "$F/corrupt-once"; echo garbage >> "\$dest"; fi
exit 0
EOF

  cat > "$F/bin/sudo" <<'EOF'
#!/usr/bin/env bash
exec "$@"
EOF
  cat > "$F/bin/systemctl" <<EOF
#!/usr/bin/env bash
echo "systemctl \$*" >> "$F/calls"
case "\$1" in
  restart)
    rm -f "$F/run/pi-helper.env"
    [ -e "$F/no-start" ] && exit 0
    echo "NETWORK_STATUS=connected" > "$F/run/pi-helper.env" ;;
  is-active) [ -e "$F/no-start" ] && exit 3; exit 0 ;;
esac
EOF
  cat > "$F/bin/journalctl" <<'EOF'
#!/usr/bin/env bash
echo "(journal)"
EOF
  cat > "$F/bin/sleep" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
  chmod +x "$F/bin"/*
}

# deploy: run deploy.sh against the current fake Pi from a scratch source dir.
deploy() {
  if [ -e "$F/no-rsync" ]; then
    # Hide rsync from the "remote" side only: the remote check runs through ssh.
    sed -i.bak 's|bash -c "\$cmd"|PATH="'"$F"'/bin-norsync:\$PATH" bash -c "\${cmd/command -v rsync/false}"|' "$F/bin/ssh"
  fi
  (cd "$F/src" && PATH="$F/bin:$PATH" DEPLOY_DIR="$F/opt" ENV_FILE="$F/run/pi-helper.env" \
    UPLOAD_TRIES="${UPLOAD_TRIES:-5}" SSH_TRIES="${SSH_TRIES:-3}" \
    bash "$HERE/deploy.sh" pi-a)
}

linked() { readlink "$F/opt/pi-helper"; }

echo "deploy: clean run"
new_pi clean
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "=== Deployed" <<<"$out" && ok "deploys" || fail "exit $rc: $out"
v=$(basename "$(linked)")
[ "$v" != pi-helper-old ] && [ -x "$F/opt/$v" ] && ok "symlink points at the new version ($v)" || fail "linked $(linked)"
grep -q "checksum verified" <<<"$out" && ok "checksum verified" || fail "$out"
! compgen -G "$F/opt/.*.part" >/dev/null && ok "no .part file left" || fail "$(ls -A "$F/opt")"
grep -q "systemctl restart pi-helper" "$F/calls" && ok "service restarted" || fail "$(cat "$F/calls")"

echo "deploy: an upload that keeps stalling resumes where it stopped"
new_pi resume
echo 3 > "$F/fail-uploads"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && ok "deploys after 3 failed tries" || fail "exit $rc: $out"
[ "$(grep -c '^rsync ' "$F/calls")" = 4 ] && ok "4 rsync tries" || fail "$(grep '^rsync ' "$F/calls")"
grep '^rsync ' "$F/calls" | awk '{print $2}' | sed 's/have=//' | awk 'NR>1 && $1<=prev {bad=1} {prev=$1} END {exit bad}' \
  && ok "each try starts from more data than the last" || fail "$(grep '^rsync ' "$F/calls")"
grep -q "upload try 1/5 failed: rsync exit 30, resuming" <<<"$out" && ok "failed tries are reported" || fail "$out"

echo "deploy: rsyncs left running by stalled tries are stopped before activating"
new_pi leftover
echo 2 > "$F/fail-uploads"
touch "$F/leave-server"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "=== Deployed" <<<"$out" && ok "deploys" || fail "exit $rc: $out"
[ "$(wc -l < "$F/servers" | tr -d ' ')" = 2 ] && ok "the test left 2 server ends running" || fail "servers: $(cat "$F/servers" 2>/dev/null)"
alive=""; while read -r p; do kill -0 "$p" 2>/dev/null && alive="$alive $p"; done < "$F/servers"
[ -z "$alive" ] && ok "none is still running" || { fail "still running:$alive"; kill $alive 2>/dev/null || true; }
pgrep -f "[r]sync --server.*$F/" >/dev/null && fail "a server end matching this Pi survived" || ok "nothing left holding the upload"

echo "deploy: an upload that never completes activates nothing"
new_pi gives-up
echo 99 > "$F/fail-uploads"
set +e; out=$(UPLOAD_TRIES=3 deploy 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "upload to pi-a failed after 3 tries; nothing activated" <<<"$out" && ok "fails after the tries run out" || fail "exit $rc: $out"
[ "$(basename "$(linked)")" = pi-helper-old ] && ok "still on the old version" || fail "linked $(linked)"
! grep -q "systemctl restart" "$F/calls" && ok "no restart" || fail "$(cat "$F/calls")"
[ "$(compgen -G "$F/opt/pi-helper-*")" = "$F/opt/pi-helper-old" ] && ok "no partial upload looks like a version" || fail "$(ls -A "$F/opt")"

echo "deploy: a corrupted upload is not activated, and is sent again"
new_pi corrupt
touch "$F/corrupt-once"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "checksum mismatch" <<<"$out" && ok "mismatch caught, then deployed" || fail "exit $rc: $out"
v=$(basename "$(linked)")
cmp -s "$F/opt/$v" "$F/src/dist/pi-helper" && ok "the activated binary is the one built" || fail "activated file differs"

echo "deploy: ssh connection failures are retried"
new_pi flaky
echo 2 > "$F/ssh-flaky"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && grep -q "ssh to pi-a failed, retrying" <<<"$out" && ok "deploys after 2 failed connections" || fail "exit $rc: $out"

echo "deploy: no rsync on the Pi"
new_pi norsync
touch "$F/no-rsync"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "rsync is not installed on pi-a" <<<"$out" && ok "clear error" || fail "exit $rc: $out"
[ "$(basename "$(linked)")" = pi-helper-old ] && ! grep -q "^rsync " "$F/calls" && ok "nothing uploaded or changed" || fail "$(cat "$F/calls")"

echo "deploy: an rsync option the local rsync rejects fails at once"
new_pi badopt
sed 's/--partial --append /--partial --append-verify /' "$HERE/deploy.sh" > "$F/deploy-badopt.sh"
set +e; out=$(cd "$F/src" && PATH="$F/bin:$PATH" DEPLOY_DIR="$F/opt" ENV_FILE="$F/run/pi-helper.env" UPLOAD_TRIES=5 SSH_TRIES=3 bash "$F/deploy-badopt.sh" pi-a 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "rejected its options; retrying won't help" <<<"$out" && ok "stops without retrying" || fail "exit $rc: $out"
[ "$(grep -c '^rsync ' "$F/calls" || true)" = 0 ] && [ "$(basename "$(linked)")" = pi-helper-old ] && ok "nothing changed" || fail "$(cat "$F/calls")"

echo "deploy: stale .part files are cleaned up"
new_pi stale
: > "$F/opt/.pi-helper-20200101-000000.part"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 0 ] && [ ! -e "$F/opt/.pi-helper-20200101-000000.part" ] && ok "removed" || fail "exit $rc: $(ls -A "$F/opt")"

echo "deploy: a service that won't start fails the deploy"
new_pi nostart
touch "$F/no-start"
set +e; out=$(deploy 2>&1); rc=$?; set -e
[ "$rc" = 1 ] && grep -q "pi-helper failed to start" <<<"$out" && ok "reported" || fail "exit $rc: $out"

echo
echo "$PASS passed, $FAILS failed"
[ "$FAILS" = 0 ]
