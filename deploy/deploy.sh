#!/usr/bin/env bash
set -euo pipefail

REMOTE="${1:?Usage: deploy.sh user@host}"
SERVICE="pi-helper"
BINARY="pi-helper"
BUILD_DIR="dist"
DEPLOY_DIR="${DEPLOY_DIR:-/opt/${SERVICE}/bin}"
MAIN="./cmd/pi-helper/"
KEEP_VERSIONS=3
ENV_FILE="${ENV_FILE:-/run/${SERVICE}.env}"
ENV_FILE_TIMEOUT=30

# A Pi whose wifi is struggling may pass pings and small SSH commands while
# any sustained transfer stalls. So every SSH call has connect and keepalive
# timeouts (a dead connection fails instead of hanging), connection failures
# are retried, and the upload resumes where it stopped.
UPLOAD_TRIES="${UPLOAD_TRIES:-30}"   # rsync attempts, each resuming the last
SSH_TRIES="${SSH_TRIES:-5}"          # attempts for each small SSH command
RETRY_SLEEP="${RETRY_SLEEP:-10}"     # seconds between attempts
RSYNC_TIMEOUT="${RSYNC_TIMEOUT:-30}" # seconds without progress before rsync gives up
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=5 -o ServerAliveCountMax=6)

VERSION=$(date +%Y%m%d-%H%M%S)
REMOTE_BIN="${BINARY}-${VERSION}"
# Uploads land here first; only a complete, checksum-verified file is renamed
# to a version, so an interrupted upload never looks like an installed one.
PART=".${REMOTE_BIN}.part"

# remote runs a command on the Pi, retrying when SSH itself fails (exit 255:
# no connection, or the connection died). A failure of the command is
# returned as is. Only use it for commands that are safe to run twice.
remote() {
  local i rc
  for i in $(seq "$SSH_TRIES"); do
    rc=0
    ssh "${SSH_OPTS[@]}" "$REMOTE" "$@" || rc=$?
    [ "$rc" = 255 ] || return "$rc"
    [ "$i" -lt "$SSH_TRIES" ] || break
    echo "  (ssh to $REMOTE failed, retrying in ${RETRY_SLEEP}s: $i/$SSH_TRIES)" >&2
    sleep "$RETRY_SLEEP"
  done
  return 255
}

# reap_stale_uploads stops rsync processes on the Pi left over from earlier
# tries of this upload. When the link stalls, the local rsync gives up but
# its server end on the Pi can live on with the file open for writing; it
# keeps it open after the rename, and systemd then can't exec the binary
# ("Text file busy", status 203/EXEC). Returns non-zero if one survives.
# The [r] keeps the pattern from matching the shell running it.
reap_stale_uploads() {
  local pat="[r]sync --server.*${PART}"
  remote "u=\$(id -un)
    pkill -u \"\$u\" -f '$pat' || true
    for i in 1 2 3 4 5 6 7 8 9 10; do
      pgrep -u \"\$u\" -f '$pat' >/dev/null || exit 0
      sleep 0.5
    done
    pkill -9 -u \"\$u\" -f '$pat' || true
    sleep 1
    ! pgrep -u \"\$u\" -f '$pat' >/dev/null"
}

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}

echo "=== Detecting remote architecture on $REMOTE ==="
REMOTE_ARCH=$(remote "uname -m")

# Map the remote machine architecture to Go build settings.
GOARM=""
case "$REMOTE_ARCH" in
  aarch64|arm64)  GOOS=linux GOARCH=arm64 ;;
  armv7l)         GOOS=linux GOARCH=arm GOARM=7 ;;
  armv6l)         GOOS=linux GOARCH=arm GOARM=6 ;;
  x86_64|amd64)   GOOS=linux GOARCH=amd64 ;;
  *)
    echo "  x Unsupported remote architecture: $REMOTE_ARCH" >&2
    exit 1
    ;;
esac
echo "  $REMOTE_ARCH -> GOOS=$GOOS GOARCH=$GOARCH${GOARM:+ GOARM=$GOARM}"

if ! remote "command -v rsync >/dev/null"; then
  echo "  x rsync is not installed on $REMOTE (sudo apt install rsync); nothing changed" >&2
  exit 1
fi

echo "=== Building $BINARY for $GOOS/$GOARCH${GOARM:+v$GOARM} ==="
env GOOS=$GOOS GOARCH=$GOARCH ${GOARM:+GOARM=$GOARM} CGO_ENABLED=0 go build \
  -ldflags "-X main.version=${VERSION}" \
  -o "$BUILD_DIR/$BINARY" "$MAIN"
WANT_SUM=$(sha256 "$BUILD_DIR/$BINARY")

RSYNC_ERR=$(mktemp)
trap 'rm -f "$RSYNC_ERR"' EXIT
echo "=== Uploading to $REMOTE ($(wc -c < "$BUILD_DIR/$BINARY" | tr -d ' ') bytes) ==="
uploaded=""
for i in $(seq "$UPLOAD_TRIES"); do
  rc=0
  # A server end left from the last try would append alongside this one.
  [ "$i" = 1 ] || reap_stale_uploads || true
  # --partial keeps what arrived when a try fails; --append sends only the
  # rest next time. (Options are limited to what macOS's openrsync, an
  # rsync 2.6.9 work-alike, supports: no --append-verify. The SHA-256 check
  # below covers integrity instead.)
  rsync --partial --append --compress --timeout="$RSYNC_TIMEOUT" \
    -e "ssh ${SSH_OPTS[*]}" "$BUILD_DIR/$BINARY" "$REMOTE:$DEPLOY_DIR/$PART" 2>"$RSYNC_ERR" || rc=$?
  cat "$RSYNC_ERR" >&2
  if grep -qiE 'unrecognized option|unknown option|usage: rsync' "$RSYNC_ERR"; then
    echo "  x the local rsync rejected its options; retrying won't help. Nothing changed on $REMOTE" >&2
    exit 1
  fi
  if [ "$rc" = 0 ]; then
    got=$(remote "sha256sum $DEPLOY_DIR/$PART" | awk '{print $1}') || got=""
    if [ "$got" = "$WANT_SUM" ]; then
      uploaded=1
      break
    fi
    remote "rm -f $DEPLOY_DIR/$PART" || true
    why="checksum mismatch (got '${got:-nothing}', want $WANT_SUM), sending it again"
  else
    why="rsync exit $rc, resuming"
  fi
  [ "$i" -lt "$UPLOAD_TRIES" ] || break
  echo "  (upload try $i/$UPLOAD_TRIES failed: $why in ${RETRY_SLEEP}s)" >&2
  sleep "$RETRY_SLEEP"
done
if [ -z "$uploaded" ]; then
  echo "  x upload to $REMOTE failed after $UPLOAD_TRIES tries; nothing activated" >&2
  exit 1
fi
echo "  v uploaded and checksum verified ($WANT_SUM)"
if ! reap_stale_uploads; then
  echo "  x an rsync from an earlier try is still running on $REMOTE and holds the upload open; nothing activated" >&2
  exit 1
fi
remote "chmod 755 $DEPLOY_DIR/$PART && mv -f $DEPLOY_DIR/$PART $DEPLOY_DIR/$REMOTE_BIN"

echo "=== Activating $REMOTE_BIN ==="
remote "ln -sfn $DEPLOY_DIR/$REMOTE_BIN $DEPLOY_DIR/$BINARY"

# The unit's ExecStartPre removes the env file on every start. /run is tmpfs and
# survives a service restart, so the previous process's file would otherwise
# linger and make the freshness check below pass against stale content. Doing it
# in the unit keeps it atomic with the restart and needs no extra sudo rights.
remote "sudo systemctl restart $SERVICE"

echo "=== Verifying ==="
sleep 2
if ! remote "sudo systemctl is-active $SERVICE >/dev/null"; then
  echo "  x $SERVICE failed to start"
  remote "sudo journalctl -u $SERVICE -n 20 --no-pager" || true
  exit 1
fi
echo "  v $SERVICE is running"

# Confirm the running binary is the one we just deployed. A service can be
# active while still running a stale binary if the symlink swap or restart
# silently failed, so is-active alone is not enough.
RUNNING_VERSION=$(remote "$DEPLOY_DIR/$BINARY -version" | awk '{print $NF}')
if [ "$RUNNING_VERSION" != "$VERSION" ]; then
  echo "  x version mismatch: expected $VERSION, running $RUNNING_VERSION"
  remote "sudo journalctl -u $SERVICE -n 20 --no-pager" || true
  exit 1
fi
echo "  v running version $RUNNING_VERSION matches deployed build"

# Confirm the daemon has written its env file (proves it reached steady state).
# The file was deleted before the restart, so its reappearance means this
# process wrote it. The daemon writes once at startup and again on the first
# real state change, and on a Pi wifi can take ~10s to associate, so wait
# rather than checking once.
echo "=== Waiting for $ENV_FILE (up to ${ENV_FILE_TIMEOUT}s) ==="
for i in $(seq "$ENV_FILE_TIMEOUT"); do
  if remote "test -s $ENV_FILE"; then
    echo "  v $ENV_FILE written by the new process after ${i}s"
    remote "cat $ENV_FILE" | sed 's/^/    /'
    ENV_FILE_OK=1
    break
  fi
  sleep 1
done

if [ -z "${ENV_FILE_OK:-}" ]; then
  echo "  x $ENV_FILE not written within ${ENV_FILE_TIMEOUT}s" >&2
  remote "sudo journalctl -u $SERVICE -n 20 --no-pager" || true
  exit 1
fi

echo "=== Cleaning old versions (keeping $KEEP_VERSIONS) ==="
# Also drops uploads that never completed (.part files, which ls skips).
remote "
  cd $DEPLOY_DIR &&
  rm -f .${BINARY}-*.part &&
  ls -t ${BINARY}-* 2>/dev/null \
    | tail -n +$((KEEP_VERSIONS + 1)) \
    | xargs -r rm --
"

echo ""
echo "=== Deployed $VERSION ==="
remote "sudo journalctl -u $SERVICE -n 10 --no-pager" || true
