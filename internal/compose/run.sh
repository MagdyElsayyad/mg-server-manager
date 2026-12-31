#!/bin/sh
# What the job container runs. The new text is in "new" next to this script.
# Arguments: action project folder file hash allow-unset [--env-file FILE]...
#   save     check the new text and put it in place
#   apply    the same, then docker compose up -d
#   restore  the same as apply, with <name>.gate-backup as the new text
#   up       docker compose up -d with the file as it is
# Exit codes: see the codes in job.go.
#
# <name>.gate-backup is the way back, so it must be a file that worked: the original, or one
# whose up succeeded. "pending" holds the hash of a file saved here whose up did not succeed
# yet. Such a file is kept as <name>.gate-replaced when the next one replaces it.
set -u
work=$(dirname "$0")
action=$1 project=$2 dir=$3 file=$4 hash=$5 unset_ok=$6
shift 6 # what is left are options for docker compose
bak=$file.gate-backup
tmp=$(dirname "$file")/.$(basename "$file").gate-new
pending=$(dirname "$file")/.$(basename "$file").gate-pending

say() { printf '==> %s\n' "$*"; }
fail() {
  code=$1
  shift
  say "$*"
  exit "$code"
}
trap 'rm -f "$work/new" "$work/out" "$work/config" "$work/envfiles" "$tmp"' EXIT

# A compose file can use any variable of its environment, so compose gets none of this
# container's own: only .env and the project's variables file count.
dc() {
  env -i PATH="$PATH" PWD="$dir" DOCKER_HOST="${DOCKER_HOST:-}" DOCKER_CONFIG="$work/docker" docker compose "$@" </dev/null 2>&1
}

# awk goes by the layout of compose's output: without it, finding nothing would mean nothing.
known_layout() {
  grep -q '^  "services": {' "$1" ||
    fail 12 "Cannot tell whether every variable has a value: this Docker Compose prints the file in another layout. Nothing was changed."
}

cd "$dir" || fail 13 "Cannot open $dir"
[ -f "$file" ] && [ ! -L "$file" ] || fail 13 "$file is not there any more. Nothing was changed."
# Compose takes a .env that is a broken link for none at all, and every variable for unset.
if [ $# -eq 0 ] && [ -L .env ] && [ ! -e .env ]; then
  fail 13 "The project's .env is a link that leads out of $dir, so its values are not known here. Nothing was changed."
fi
case $action in
save | apply) src=$work/new ;;
restore)
  src=$bak
  [ -f "$bak" ] && [ ! -L "$bak" ] || fail 13 "There is no old file to put back: $bak is missing."
  ;;
*) src= ;;
esac
check=$file
if [ -n "$src" ]; then
  # Copying the old file first gives the new one its owner and mode.
  { rm -f "$tmp" && cp -p "$file" "$tmp" && cat "$src" >"$tmp"; } || fail 13 "Cannot write in the folder of $file. Nothing was changed."
  check=$tmp
fi

say "Checking the file"
dc --project-directory "$dir" -p "$project" "$@" -f "$check" config -q >"$work/out"
rc=$?
cat "$work/out"
[ "$rc" -eq 0 ] || fail 10 "Docker Compose does not accept the file. Nothing was changed."
if [ "$action" != save ]; then
  if grep -q -e '[^A-Za-z0-9_]HOME[\"]* variable is not set' -e 'environment lacks HOME' "$work/out"; then
    fail 11 "The file uses your home folder (~ or \$HOME), which is not known here. Nothing was changed."
  fi
  if [ "$unset_ok" != 1 ]; then
    # Compose gives no warning for a variable that is only named under environment: and has
    # no value: it is null here, and the container would start without it. The resolved
    # file holds secrets, so only the names are printed.
    dc --project-directory "$dir" -p "$project" "$@" -f "$check" config --format json >"$work/config" ||
      fail 12 "Cannot tell whether every variable has a value: this Docker Compose does not list them. Nothing was changed."
    known_layout "$work/config"
    # This form lists the env_file entries: compose skips an optional one it does not find,
    # also when only the job cannot see it. Compose has it since 2.35.
    if dc --project-directory "$dir" -p "$project" "$@" -f "$check" config --no-env-resolution --format json >"$work/envfiles"; then
      known_layout "$work/envfiles"
    elif grep -q required "$check"; then
      fail 12 "Cannot tell whether an optional env_file is missing: the runner image needs Docker Compose 2.35 or newer for that. Nothing was changed."
    fi
    names=$(awk '
      /^  "/ { services = ($0 == "  \"services\": {") }
      /^      "/ { env = (services && $0 == "      \"environment\": {") }
      env && /^        "[^"]*": null,?$/ { split($0, part, "\""); print "No value for " part[2] }' "$work/config" | sort -u)
    away=$(awk '
      /^  "/ { services = ($0 == "  \"services\": {") }
      /^      "/ { files = (services && $0 == "      \"env_file\": [") }
      files && sub(/^          "path": "/, "") { sub(/",?$/, ""); gsub(/\\u0026/, "\\&"); gsub(/\\u003c/, "<"); gsub(/\\u003e/, ">"); print }' "$work/envfiles" | sort -u |
      while IFS= read -r p; do
        case $p in
        "$dir"/*) [ -L "$p" ] && [ ! -e "$p" ] ;;
        *) true ;;
        esac && printf 'Outside the folder, so not read: env_file %s\n' "$p"
      done)
    [ -z "$names$away" ] || printf '%s\n' "$names" "$away" | sed '/^$/d'
    if [ -n "$names$away" ] || grep -q 'variable is not set' "$work/out"; then
      fail 12 "The file uses values that are not known here. Nothing was changed."
    fi
  fi
fi

now=$(sha256sum <"$file" | cut -d' ' -f1)
[ "$now" = "$hash" ] || fail 14 "The file changed on the server in the meantime. Nothing was changed."
if [ -n "$src" ]; then
  sync "$tmp" 2>/dev/null
  old=$bak
  if [ "$action" != restore ] && [ -f "$pending" ] && [ ! -L "$pending" ] && [ "$(cat "$pending")" = "$now" ]; then
    old=$file.gate-replaced
  fi
  { [ ! -d "$old" ] && rm -f "$old.new" && cp -p "$file" "$old.new"; } || fail 13 "Cannot write in the folder of $file. Nothing was changed."
  # In both orders the file that worked is under one of the two names at any moment.
  if [ "$action" = restore ]; then
    mv -f "$tmp" "$file" && mv -f "$old.new" "$old" && rm -f "$pending"
  else
    mv -f "$old.new" "$old" && rm -f "$pending" && sha256sum <"$tmp" | cut -d' ' -f1 >"$pending" && mv -f "$tmp" "$file"
  fi || fail 13 "Cannot replace $file."
  say "Saved $file. The file it replaced is now $old"
fi
if [ "$action" != save ]; then
  say "Running docker compose up -d"
  dc --project-directory "$dir" -p "$project" "$@" -f "$file" up -d || fail 15 "docker compose up failed."
  rm -f "$pending"
fi
say "Done"
