#!/bin/sh
# What a backup job container runs. Its settings are environment variables and its secrets
# are files in /mg-job; names and IDs only ever appear as "$VARIABLES". Lines that start
# with "==> " are read by the gate (see parseLog).
set -eu -o pipefail
say() { printf '==> %s\n' "$*"; }
fail() { say "Failed: $*"; exit 1; }

export HOME=/tmp RESTIC_CACHE_DIR=/tmp/restic-cache RESTIC_PASSWORD_FILE=/mg-job/password
if ! restic backup --help 2>/dev/null | grep stdin-from-command >/dev/null; then
  say "Failed: the runner image has no restic 0.17 or newer"
  exit 90
fi
if [ -f /mg-job/s3-key ]; then
  AWS_ACCESS_KEY_ID=$(cat /mg-job/s3-key)
  AWS_SECRET_ACCESS_KEY=$(cat /mg-job/s3-secret)
  export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
fi

script=$(cat /mg-job/db.sh)
# db <container> <action>: runs the fixed script for this database inside a container.
db() { docker exec -i "$1" sh -c "$script" db "$2"; }
tables() { db "$1" tables </dev/null | sed -n 's/^tables[[:space:]]*/==> Tables: /p'; }
# reason: what a failed command said, from /tmp/err, without restic's JSON around it.
reason() {
  why=$(sed -n 's/^subprocess docker: //p' /tmp/err | grep . | tail -n 1) || true
  [ -n "$why" ] || why=$(sed -n 's/.*"message":"\(Fatal[^"]*\)".*/\1/p' /tmp/err | tail -n 1)
  [ -n "$why" ] || why=$(grep '^Fatal: ' /tmp/err | tail -n 1) || true
  [ -n "$why" ] || why=$(grep . /tmp/err | tail -n 1) || true
  printf '%s' "$why"
}
# quote: what a database says must not look like a line for the gate.
quote() { sed 's/^==>/ ==>/'; }
show_err() { grep -v '^{' /tmp/err | tail -c 8000 | quote >&2 || true; }

# On its own restic tries for a quarter of an hour to reach an address that does not answer.
# --no-lock: a job killed while it cleaned up leaves a lock that is only removed below.
say "Opening the destination"
limit=
if command -v timeout >/dev/null 2>&1; then limit="timeout 120"; fi
rc=0
$limit restic cat config --no-lock >/dev/null 2>/tmp/err || rc=$?
case $rc in
0) ;;
124|130|143)
  show_err
  fail "the destination did not answer within two minutes. For S3 storage, check the endpoint and the region in the backup settings, and this server's firewall"
  ;;
10)
  if [ "$MG_ACTION" != backup ]; then fail "there is no backup repository at the destination"; fi
  if [ "$MG_NEW" != 1 ]; then
    fail "the backup repository is gone from the destination. If it is on a disk that is not mounted, mount it. If it was deleted, tick \"Start a new repository\" in the backup settings"
  fi
  say "Setting up the backup repository"
  restic init --quiet 2>/tmp/err || fail "the repository could not be created: $(reason)"
  ;;
12)
  say "Repository: other password"
  fail "the backup password does not open the repository that is already at the destination. If it is another server's, give this server its own folder or prefix in the backup settings. If it is this server's, enter the password it was made with there, or leave it empty if backups worked here before"
  ;;
*)
  show_err
  fail "the destination could not be opened: $(reason)"
  ;;
esac
say "Repository: open"
# Removes the locks this server's own dead jobs left, and any that nobody renewed for half
# an hour. A job of another server has another host name, so its lock stays.
restic unlock --quiet || true

case "$MG_ACTION" in
backup)
  say "Superuser: $(db "$MG_CONTAINER" user </dev/null 2>/dev/null | tr -d '\r\n')"
  tables "$MG_CONTAINER" 2>/dev/null || say "Warning: the tables could not be counted, so a restore test has less to compare with"
  say "Dumping $MG_DB"
  # restic runs the dump itself: when the dump fails, restic saves no snapshot.
  rc=0
  restic backup --json --quiet --retry-lock 5m --host "$MG_HOST" --tag "$MG_DB" --stdin-filename "$MG_DB.sql" \
    --stdin-from-command -- docker exec "$MG_CONTAINER" sh -c "$script" db dump >/tmp/out 2>/tmp/err || rc=$?
  show_err
  id=$(sed -n 's/.*"snapshot_id":"\([0-9a-f]*\)".*/\1/p' /tmp/out)
  if [ $rc -ne 0 ]; then
    # An empty dump exits with 3 and leaves an empty snapshot, which must not count.
    if [ -n "$id" ]; then restic forget --quiet "$id" || true; fi
    if grep -q 'command failed' /tmp/err; then fail "the dump failed, so no backup was saved: $(reason)"; fi
    fail "the backup could not be saved: $(reason)"
  fi
  [ -n "$id" ] || fail "restic named no snapshot"
  size=$(sed -n 's/.*"total_bytes_processed":\([0-9]*\).*/\1/p' /tmp/out)
  added=$(sed -n 's/.*"data_added_packed":\([0-9]*\).*/\1/p' /tmp/out)
  say "Snapshot: $id ${size:-0} ${added:-0}"
  say "Removing backups past $MG_KEEP_DAILY daily and $MG_KEEP_WEEKLY weekly ones"
  # Of a day only the newest is kept, so the days that still change are left alone: a
  # backup made after an accident must not replace the good one from that morning.
  set -- --keep-within 2d --keep-daily "$MG_KEEP_DAILY"
  if [ "$MG_KEEP_WEEKLY" != 0 ]; then set -- "$@" --keep-weekly "$MG_KEEP_WEEKLY"; fi
  if ! restic forget --quiet --retry-lock 5m --host "$MG_HOST" --tag "$MG_DB" --group-by host,tags "$@" --prune >/dev/null 2>/tmp/err; then
    show_err
    say "Warning: the backup is saved, but old ones could not be removed: $(reason)"
  fi
  ;;
restore-test)
  say "Checking the repository"
  rc=0
  restic check --quiet --retry-lock 5m >/tmp/err 2>&1 || rc=$?
  if [ $rc -ne 0 ]; then show_err; fi
  if [ $rc -eq 11 ]; then fail "something else is using the repository, so it could not be checked. Give each server its own folder or prefix"; fi
  if [ $rc -ne 0 ]; then fail "the repository has errors: $(reason)"; fi
  say "Waiting for the throw-away database"
  tries=0
  until db "$MG_CONTAINER" ready </dev/null 2>/dev/null; do
    tries=$((tries + 1))
    if [ "$(docker inspect -f '{{.State.Running}}' "$MG_CONTAINER" 2>/dev/null)" != true ]; then
      docker logs --tail 20 "$MG_CONTAINER" 2>&1 | tail -c 4000 | quote >&2 || true
      fail "the throw-away database stopped while it was starting"
    fi
    [ $tries -lt 200 ] || fail "the throw-away database did not start in time"
    sleep 2
  done
  say "Restoring snapshot $MG_SNAPSHOT"
  rc=0
  restic dump --quiet --retry-lock 5m "$MG_SNAPSHOT" "/$MG_DB.sql" 2>/tmp/err | db "$MG_CONTAINER" restore 2>/tmp/err2 || rc=$?
  if [ $rc -ne 0 ]; then
    # The restore's own error comes first: a reader that stops also breaks restic's pipe.
    if grep -q . /tmp/err2; then cp /tmp/err2 /tmp/err; fi
    show_err
    fail "the backup could not be restored: $(reason)"
  fi
  if ! tables "$MG_CONTAINER" 2>/tmp/err; then
    show_err
    fail "the restored tables could not be read"
  fi
  ;;
*) fail "unknown action" ;;
esac
say "Done"
