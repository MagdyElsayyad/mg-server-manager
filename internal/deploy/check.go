package deploy

import "fmt"

// How long the check after a deploy may wait for the app to come up, in seconds.
const (
	MinCheckUp = 10
	MaxCheckUp = 600
)

// CheckUpLimit validates the seconds a deploy waits for the app to come up (0: no
// check) against the deploy's own time limit, which would otherwise end it first.
func CheckUpLimit(seconds, timeoutMin int) error {
	if seconds == 0 {
		return nil
	}
	if seconds < MinCheckUp || seconds > MaxCheckUp {
		return fmt.Errorf("wait %d to %d seconds for the app to come up", MinCheckUp, MaxCheckUp)
	}
	if seconds >= timeoutMin*60 {
		return fmt.Errorf("waiting %d seconds for the app to come up does not fit in the time limit of %d min: raise the time limit or wait less", seconds, timeoutMin)
	}
	return nil
}

// checkScript looks at the containers docker compose started from the app's folder:
// "check.sh before" notes how they are ahead of the deploy command, and "check.sh
// <seconds>" waits after it until all of them are up. Compose labels each container
// with the folder of its compose file, so this finds the right ones whatever project
// name, file or profile the command used. "docker compose up --wait" would not do: it
// fails on a one-shot service (a migration) that ended well.
//
// The last line it prints becomes the run's message. It runs in busybox's sh.
const checkScript = `#!/bin/sh
set -u
here=${0%/*}
settle=10 # seconds everything must stay up, with no restart
say() { printf '==> %s\n' "$*"; }

# ids prints the folder's containers, without those of "docker compose run".
ids() {
  all=$(docker ps -a --no-trunc --filter label=com.docker.compose.project.working_dir \
    --format '{{.ID}}|{{.Label "com.docker.compose.oneoff"}}|{{.Label "com.docker.compose.project.working_dir"}}') || return 1
  printf '%s\n' "$all" | while IFS='|' read -r id oneoff dir; do
    case $oneoff in [Tt]rue) continue ;; esac
    case $dir in "$MG_DIR" | "$MG_DIR"/*) printf '%s\n' "$id" ;; esac
  done
}

states() {
  list=$(ids) || return 1
  [ -n "$list" ] || return 0
  # $list is unquoted on purpose: one argument per container. The field is .ID, not .Id
  # as in the JSON: docker would then fail on any container without a health check.
  # An exit code says so when the container ran out of memory: 137 alone may be a stop.
  docker inspect --type container -f '{{.ID}}|{{.State.StartedAt}}|{{.State.Status}}|{{.State.ExitCode}}{{if and .State.ExitCode .State.OOMKilled}}, out of memory{{end}}|{{with .State.Health}}{{.Status}}{{end}}|{{.Name}}|{{index .Config.Labels "com.docker.compose.service"}}' $list
}

if [ "$1" = before ]; then
  states >"$here/before" 2>/dev/null || true
  exit 0
fi

# fail ends the check with a message, after the last log lines of container $2.
fail() {
  if [ -n "${2:-}" ]; then
    say "Last log lines of $3:"
    docker logs --tail 20 "$2" 2>&1 | cut -c1-2000 | sed 's/^/    /'
  fi
  say "$1"
  exit 1
}

# judge sorts the containers in $now. It sets bad (one failed), wait (one is not up
# yet) or moved (one started since the last look), each with its container, and count.
judge() {
  bad='' wait='' moved='' count=0
  while IFS='|' read -r id started state code health name service; do
    [ -n "$id" ] || continue
    name=${name#/}
    what=${service:-$name}
    # Stopped before the deploy command ran, and left alone by it: not part of this
    # deploy (an old service, a profile that is off).
    case $state in
    exited | dead | created)
      if grep -qxF "$id|$started|$state|$code|$health|/$name|$service" "$here/before" 2>/dev/null; then continue; fi
      ;;
    esac
    # Running before the command and killed by a stop signal when it ended: the command
    # stopped it (the old half of a blue/green deploy). One seen up since then was not.
    case $state/$code in
    exited/143 | exited/137)
      case $seen in
      *"$id|$started|running|"*) ;;
      *) if grep -qF "$id|$started|running|" "$here/before" 2>/dev/null; then continue; fi ;;
      esac
      ;;
    esac
    count=$((count + 1))
    case $state in
    running)
      case $health in
      '' | none | healthy) ;;
      unhealthy)
        [ -n "$bad" ] || bad="$what is unhealthy" bad_id=$id bad_name=$name
        continue
        ;;
      *) [ -n "$wait" ] || wait="$what is not healthy yet" wait_id=$id wait_name=$name ;;
      esac
      case $seen in
      '' | *"$id|$started|"*) ;; # nothing to compare with on the first look
      *) [ -n "$moved" ] || moved="$what keeps restarting" moved_id=$id moved_name=$name ;;
      esac
      ;;
    exited)
      [ "$code" = 0 ] || [ -n "$bad" ] || bad="$what exited with code $code" bad_id=$id bad_name=$name
      ;;
    dead) [ -n "$bad" ] || bad="$what is dead" bad_id=$id bad_name=$name ;;
    restarting) [ -n "$wait" ] || wait="$what keeps restarting (exit code $code)" wait_id=$id wait_name=$name ;;
    *) [ -n "$wait" ] || wait="$what is still $state" wait_id=$id wait_name=$name ;;
    esac
  done <<END
$now
END
}

limit=$1
say "Checking that the app came up (waiting up to $limit seconds)"
begin=$(date +%s)
seen='' up='' told=''
while :; do
  if now=$(states 2>"$here/err"); then
    judge
    if [ -n "$bad" ]; then fail "$bad" "$bad_id" "$bad_name"; fi
    if [ "$count" = 0 ]; then
      say "The command started no docker compose containers from this folder: nothing to check"
      exit 0
    fi
    seen=$now
  else
    # A container removed between the two calls also lands here: look again.
    wait="Docker did not list the containers: $(tail -n 1 "$here/err")" wait_id='' wait_name='' moved=''
  fi
  t=$(($(date +%s) - begin))
  if [ -z "$wait$moved" ]; then
    [ -n "$up" ] || up=$t
    if [ $((t - up)) -ge "$settle" ]; then
      say "The app is up: $count container(s) checked"
      exit 0
    fi
  else
    up=''
    if [ "$t" -ge "$limit" ]; then
      if [ -n "$wait" ]; then fail "Not up after $limit seconds: $wait" "$wait_id" "$wait_name"; fi
      fail "Not up after $limit seconds: $moved" "$moved_id" "$moved_name"
    fi
    if [ -n "$wait" ] && [ "$wait" != "$told" ]; then
      say "Waiting: $wait"
      told=$wait
    fi
  fi
  sleep 2
done
`
