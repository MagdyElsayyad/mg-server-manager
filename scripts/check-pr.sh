#!/usr/bin/env bash
# Runs a pull request's checks on this computer without trusting its code: vet, tests,
# tests with the race detector, builds for both released platforms, gofmt and the panel's
# JavaScript, all at the same time.
#
#   scripts/check-pr.sh 28                    pull request 28, merged into master
#   scripts/check-pr.sh my-branch             a local branch or commit, merged into master
#   scripts/check-pr.sh master                master itself, to compare a failure with
#   scripts/check-pr.sh 28 -- 'go test -run TestX ./internal/alerts'
#                                             one command in the same sandbox
#
# The code only ever exists inside a container that has no network, no Docker socket, no
# folder of this computer, no capabilities and no root. Nothing is checked out here.
# Needs git 2.38 or newer and Docker. The pull request's head is kept as
# refs/review/<number> for reading.
set -euo pipefail
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' # Git Bash would rewrite container paths

cd "$(git rev-parse --show-toplevel)"
what=${1:?usage: scripts/check-pr.sh <pull request number | branch> [-- command]}
cmd=
if [ "${2:-}" = -- ]; then cmd=${3:?give a command after --}; fi

git fetch -q origin +refs/heads/master:refs/remotes/origin/master
base=$(git rev-parse origin/master)
if [[ $what =~ ^[0-9]+$ ]]; then
  git fetch -q origin "+refs/pull/$what/head:refs/review/$what"
  head=$(git rev-parse "refs/review/$what")
elif [ "$what" = master ]; then
  head=$base
else
  head=$(git rev-parse --verify --end-of-options "$what^{commit}")
fi
# What master would hold after the merge: that is what has to work, not the branch alone.
if ! tree=$(git merge-tree --write-tree --name-only "$base" "$head"); then
  echo "CONFLICT with master, nothing was run:"
  sed 1d <<<"$tree"
  exit 1
fi
echo "checking ${head:0:12} merged into master ${base:0:12}"

# The Go of go.mod, node for the panel's code, and the standard library already compiled,
# so that a run only compiles this repository. Holds nothing from any pull request.
image=mg-pr-check:1
if ! docker image inspect "$image" >/dev/null 2>&1; then
  echo "building $image (first run only)"
  docker build -q -t "$image" - >/dev/null <<'EOF'
FROM node:22-bookworm-slim AS node
FROM golang:1.26
COPY --from=node /usr/local/bin/node /usr/local/bin/node
RUN useradd -m -u 1000 check && mkdir /mod && chown check /mod
USER check
ENV GOTOOLCHAIN=local GOFLAGS=-mod=readonly GOMODCACHE=/mod
RUN go build std & go build -race std & \
    CGO_ENABLED=0 GOARCH=amd64 go build -trimpath std & \
    CGO_ENABLED=0 GOARCH=arm64 go build -trimpath std & wait
WORKDIR /tmp
EOF
fi

mods=mg-pr-check-$$
trap 'docker volume rm -f "$mods" >/dev/null 2>&1 || true' EXIT
docker volume create "$mods" >/dev/null
source_tar() { git -c core.autocrlf=false archive --format=tar "${tree%%$'\n'*}"; }
limits=(--rm -i --cap-drop ALL --security-opt no-new-privileges --memory 8g --cpus 12 --pids-limit 4096)

# The only step with a network: it downloads modules (checked against go.sum) and runs
# none of the pull request's code.
source_tar | docker run "${limits[@]}" -v "$mods:/mod" "$image" \
  sh -c 'mkdir src && tar x -C src && cd src && go mod download'

source_tar | docker run "${limits[@]}" --network none -v "$mods:/mod:ro" -e CMD="$cmd" \
  -e CHANGED="$(git diff --name-only "$base" "${tree%%$'\n'*}")" "$image" bash -c '
mkdir src out && tar x -C src && cd src
if [ -n "$CMD" ]; then exec bash -c "$CMD"; fi

js() {
  cat >/tmp/link.mjs <<"EOF"
// Parses every module of the panel and links its imports, without running any of it:
// finds syntax errors, missing files and names a module does not export.
import vm from "node:vm"; import fs from "node:fs"; import path from "node:path";
const dir = "web/static", seen = new Map();
const load = f => {
  if (!seen.has(f)) seen.set(f, new vm.SourceTextModule(fs.readFileSync(f, "utf8"), { identifier: f }));
  return seen.get(f);
};
let bad = 0;
for (const f of fs.readdirSync(dir).filter(f => f.endsWith(".js"))) {
  try {
    const m = load(path.join(dir, f));
    if (m.status === "unlinked") await m.link((s, from) => load(path.join(path.dirname(from.identifier), s)));
  } catch (e) { bad = 1; console.log(`${f}: ${e.stack.split("\n").slice(0, 5).join("\n")}`); }
}
process.exit(bad);
EOF
  node --no-warnings --experimental-vm-modules /tmp/link.mjs
}
build() { CGO_ENABLED=0 GOARCH=$1 go build -trimpath -o /dev/null ./cmd/gate && CGO_ENABLED=0 GOARCH=$1 go build -trimpath -o /dev/null ./cmd/agent; }
format() { # only files this change touches
  gofmt -l . >/tmp/fmt; ! grep -Fx -f /tmp/fmt <<<"$CHANGED"
}
# internal/server hashes a password in most tests, which the race detector makes very
# slow. Its tests run spread over processes; the plain test run keeps them together.
slow=./internal/server
race_rest() { go test -race -v $(go list ./... | grep -v "/internal/server$"); }
race_server() {
  [ -d "$slow" ] || return 0
  go test -race -c -o /tmp/server.test "$slow" || return 1
  [ -f /tmp/server.test ] || return 0 # no tests in it
  cd "$slow" || return 1
  local all list ran n=8 i p=() bad=0
  all=$(/tmp/server.test -test.list . | grep -E "^(Test|Example|Fuzz)") || return 1
  for ((i = 0; i < n; i++)); do
    list=$(awk -v n=$n -v i=$i "NR % n == i" <<<"$all" | paste -sd "|")
    [ -n "$list" ] || continue
    /tmp/server.test -test.v -test.timeout 10m -test.run "^($list)\$" >"/tmp/shard$i" 2>&1 & p+=($!)
  done
  for i in "${p[@]}"; do wait "$i" || bad=1; done
  cat /tmp/shard*
  ran=$(cat /tmp/shard* | grep -cE "^=== RUN +[^/]+$")
  [ "$ran" = "$(wc -l <<<"$all")" ] || { echo "FAIL: only $ran of $(wc -l <<<"$all") tests ran"; bad=1; }
  return $bad
}
names=(); pids=()
start() { local n=$1; shift; ( s=$SECONDS; "$@"; r=$?; echo $((SECONDS - s)) >"/tmp/out/$n.time"; exit $r ) >"/tmp/out/$n" 2>&1 & names+=("$n"); pids+=($!); }
start vet go vet ./...
start test go test -v ./...
start race race_rest
start race-server race_server
start build-amd64 build amd64
start build-arm64 build arm64
start gofmt format
start js js

failed=0
for i in "${!names[@]}"; do
  n=${names[$i]} r=ok
  wait "${pids[$i]}" || { r=FAIL; failed=1; }
  printf "%-12s %-5s %ss\n" "$n" "$r" "$(cat "/tmp/out/$n.time")"
done
for n in "${names[@]}"; do
  case $n in
  test | race*) # -v is there to see skipped tests; show what failed, not what passed
    grep -E "^\s*--- SKIP" -A1 "/tmp/out/$n" >"/tmp/out/$n.skip" && [ "$n" = test ] && { echo; echo "== skipped tests (not checked here)"; cat "/tmp/out/$n.skip"; }
    grep -qE "^(FAIL|panic:)|DATA RACE|^# |build failed" "/tmp/out/$n" || continue
    echo; echo "== $n"
    grep -vE "^\s*(=== (RUN|PAUSE|CONT|NAME)|--- (PASS|SKIP))|^(ok|PASS|\?)\s*" "/tmp/out/$n" | grep -vE "^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9:]{8} " | head -200
    ;;
  *) [ -s "/tmp/out/$n" ] && { echo; echo "== $n"; head -100 "/tmp/out/$n"; } ;;
  esac
done
exit $failed
'
