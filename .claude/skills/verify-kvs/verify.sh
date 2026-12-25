#!/usr/bin/env bash
# Launch, check, drive and tear down a disposable kvs built from this tree. SKILL.md has the guide.
set -u

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../../.." && pwd)
run=${KVS_VERIFY_RUN:-default}
port=${KVS_VERIFY_PORT:-17379}
case $run in *[!A-Za-z0-9_-]* | "") echo "KVS_VERIFY_RUN: letters, digits, - and _ only" >&2; exit 2 ;; esac
scratch="$root/dist/verify/$run/scratch"
evidence="$root/dist/verify/$run/evidence"
bin="$scratch/kvs"

die() { echo "verify: $*" >&2; exit 1; }

resp_port() { echo $((port + $1)); }
http_port() { echo $((port + 10 + $1)); }
grpc_port() { echo $((port + 20 + $1)); }
raft_port() { echo $((port + 30 + $1)); }

nodes() { if [ "$(cat "$scratch/mode")" = cluster ]; then echo 0 1 2; else echo 0; fi; }
need_run() {
  [ -f "$scratch/mode" ] || die "run '$run' is not up"
  port=$(cat "$scratch/port")
}
need_node() {
  need_run
  case " $(nodes) " in *" ${1:-} "*) ;; *) die "no node '${1:-}' in this run; have: $(nodes)" ;; esac
}

# A pid file can outlive its process, so the pid also has to be running this run's own binary.
ours() {
  [ -f "$scratch/$1.pid" ] || return 1
  case "$(ps -ww -o command= -p "$(cat "$scratch/$1.pid")" 2>/dev/null)" in "$bin serve "*) return 0 ;; esac
  return 1
}
listener() { lsof -nP -iTCP:"$1" -sTCP:LISTEN -t 2>/dev/null; }
rcli() {
  local i=$1; shift
  # Even an empty REDISCLI_AUTH makes redis-cli send AUTH, which an open server refuses.
  unset REDISCLI_AUTH
  [ -z "${KVS_VERIFY_PASSWORD:-}" ] || export REDISCLI_AUTH=$KVS_VERIFY_PASSWORD
  redis-cli -e -h 127.0.0.1 -p "$(resp_port "$i")" "$@"
}
info() { rcli "$1" INFO replication 2>/dev/null </dev/null | tr -d '\r'; }
build() { (cd "$root" && go build -buildvcs=false -ldflags "-X main.version=verify-$run" -o "$1" ./cmd/kvs); }

# until_ok <tries> <command...>: poll every 0.1s.
until_ok() {
  local tries=$1; shift
  until "$@"; do tries=$((tries - 1)); [ "$tries" -gt 0 ] || return 1; sleep 0.1; done
}
usable() {
  ours "$1" && [ "$(rcli "$1" PING 2>/dev/null </dev/null)" = PONG ] &&
    curl -fsS --max-time 2 "http://127.0.0.1:$(http_port "$1")/healthz" >/dev/null 2>&1 &&
    "$scratch/kvsgrpc" "127.0.0.1:$(grpc_port "$1")" health >/dev/null 2>&1
}
# await_usable gives up at once when the process has exited, which is how a refused start looks.
await_usable() {
  local tries=300
  until usable "$1"; do
    kill -0 "$(cat "$scratch/$1.pid")" 2>/dev/null || return 1
    tries=$((tries - 1)); [ "$tries" -gt 0 ] || return 1
    sleep 0.1
  done
}
# connected_slaves counts admitted members, running or not.
joined() { info 0 | grep -qx connected_slaves:2; }

start_node() {
  local i=$1 mode
  mode=$(cat "$scratch/mode")
  ours "$i" && die "node $i is already running"
  set -- --resp-addr "127.0.0.1:$(resp_port "$i")" --http-addr "127.0.0.1:$(http_port "$i")" \
    --grpc-addr "127.0.0.1:$(grpc_port "$i")"
  [ "$mode" = memory ] || set -- "$@" --data-dir "$scratch/data$i"
  if [ "$mode" = cluster ]; then
    set -- "$@" --raft-addr "127.0.0.1:$(raft_port "$i")"
    [ "$i" = 0 ] || set -- "$@" --join "127.0.0.1:$(resp_port 0)"
  fi
  # KVS_* would silently fill in any flag not passed, so only the RESP password goes through.
  env -u KVS_DATA_DIR -u KVS_RAFT_ADDR -u KVS_JOIN -u KVS_NODE_ID -u KVS_HTTP_GRPC_PASSWORD \
    KVS_RESP_PASSWORD="${KVS_VERIFY_PASSWORD:-}" \
    nohup "$bin" serve "$@" >>"$scratch/node$i.log" 2>&1 </dev/null &
  echo $! >"$scratch/$i.pid"
}
gone() { ! ours "$1"; }
stop_node() {
  ours "$1" || return 0
  kill "-$2" "$(cat "$scratch/$1.pid")"
  until_ok 100 gone "$1" || die "node $1 did not exit after SIG$2"
}

down() {
  [ -d "$scratch" ] || { echo "run '$run' is already down"; return 0; }
  local i log
  for i in 0 1 2; do stop_node "$i" TERM; done
  mkdir -p "$evidence"
  for log in "$scratch"/node*.log; do [ ! -f "$log" ] || cp "$log" "$evidence/"; done
  rm -rf "$scratch"
  echo "down; evidence kept in $evidence"
}

up() {
  local mode=${1:-durable} i p tool
  case $mode in memory | durable | cluster) ;; *) die "mode is memory, durable or cluster" ;; esac
  for tool in go redis-cli curl lsof timeout; do command -v "$tool" >/dev/null || die "$tool not on PATH"; done
  for i in 0 1 2; do
    for p in $(resp_port $i) $(http_port $i) $(grpc_port $i) $(raft_port $i); do
      [ -z "$(listener "$p")" ] || die "port $p is taken; set KVS_VERIFY_PORT"
    done
  done
  mkdir -p "$(dirname "$scratch")" "$evidence"
  mkdir "$scratch" 2>/dev/null || die "run '$run' already exists; 'down' it or set KVS_VERIFY_RUN"
  echo "$port" >"$scratch/port"
  echo "$mode" >"$scratch/mode"
  if ! { build "$bin" && (cd "$root" && go build -o "$scratch/kvsgrpc" "$here/grpc.go"); }; then
    down; die "build failed"
  fi
  for i in $(nodes); do start_node "$i"; done
  for i in $(nodes); do
    await_usable "$i" || { cat "$scratch/node$i.log" >&2; down; die "node $i never became usable"; }
  done
  if [ "$mode" = cluster ]; then
    until_ok 300 joined || { cat "$scratch"/node*.log >&2; down; die "the cluster never reached three nodes"; }
  fi
  echo "up: run=$run mode=$mode"
  for i in $(nodes); do
    echo "node $i: resp=$(resp_port "$i") http=$(http_port "$i") grpc=$(grpc_port "$i") log=$scratch/node$i.log"
  done
}

doctor() {
  need_run
  local bad=0 i p pid
  ok() { echo "ok   $*"; }
  bad() { echo "FAIL $*"; bad=1; }
  if build "$scratch/kvs.current" && cmp -s "$bin" "$scratch/kvs.current"; then
    ok "binary matches the working tree ($("$bin" version))"
  else
    bad "binary is older than the working tree, or the tree does not build: down, then up"
  fi
  rm -f "$scratch/kvs.current"
  for i in $(nodes); do
    if ! ours "$i"; then bad "node $i is not running"; continue; fi
    pid=$(cat "$scratch/$i.pid")
    for p in $(resp_port "$i") $(http_port "$i") $(grpc_port "$i"); do
      [ "$(listener "$p")" = "$pid" ] || bad "port $p is not held by node $i (pid $pid)"
    done
    if usable "$i"; then
      ok "node $i pid $pid answers RESP, HTTP and gRPC; $(info "$i" | grep '^role:')"
    else
      bad "node $i is running but not usable (wrong KVS_VERIFY_PASSWORD?)"
    fi
  done
  if [ "$(cat "$scratch/mode")" = cluster ]; then
    i=$(find_leader) && info "$i" | grep -qx connected_slaves:2 &&
      ok "node $i leads; both other nodes are members" || bad "no leader with both other nodes as members"
  fi
  return $bad
}

find_leader() {
  local i
  for i in $(nodes); do
    if ours "$i" && info "$i" | grep -qx role:master; then echo "$i"; return 0; fi
  done
  return 1
}

# drive <stdin-text> <command...>: run it, and append command, output and exit code to the transcript.
drive() {
  local input=$1 file="$evidence/${KVS_VERIFY_FEATURE:-drive}.log" rc
  shift
  mkdir -p "$evidence"
  {
    printf '# %s\n$ verify.sh' "$(date -u +%FT%TZ)"
    printf ' %q' "${argv[@]}"
    printf '\n'
    [ -z "$input" ] || printf '%s\n' "$input" | sed 's/^/< /'
  } >>"$file"
  printf '%s\n' "$input" | "$@" 2>&1 | tee -a "$file"
  rc=${PIPESTATUS[1]}
  printf '[exit %s]\n\n' "$rc" >>"$file"
  return "$rc"
}

argv=("$@")
cmd=${1:-help}
[ $# -eq 0 ] || shift
case $cmd in
up) up "$@" ;;
down) down ;;
doctor) doctor ;;
stop) need_node "${1:-}"; stop_node "$1" "${2:-TERM}" ;;
start)
  need_node "${1:-}"; start_node "$1"
  await_usable "$1" || { tail -20 "$scratch/node$1.log" >&2; die "node $1 never became usable"; } ;;
leader) need_run; until_ok 200 find_leader || die "no leader after 20s" ;;
resp)
  need_node "${1:-}"; i=$1; shift
  # With no command, read one per line from stdin over a single connection (MULTI, WATCH).
  if [ $# -eq 0 ]; then drive "$(cat)" rcli "$i"; else drive "" rcli "$i" "$@"; fi ;;
http)
  need_node "${1:-}"; [ $# -ge 3 ] || die "usage: http <node> <METHOD> <path> [body]"
  url="http://127.0.0.1:$(http_port "$1")$3"
  if [ $# -ge 4 ]; then drive "" curl -sS -i --max-time 10 -X "$2" --data-raw "$4" "$url"
  else drive "" curl -sS -i --max-time 10 -X "$2" "$url"; fi ;;
grpc) need_node "${1:-}"; i=$1; shift; drive "" "$scratch/kvsgrpc" "127.0.0.1:$(grpc_port "$i")" "$@" ;;
cli) need_run; drive "" timeout 10 "$bin" "$@" ;;
*)
  cat <<USAGE
verify.sh up [memory|durable|cluster]      build this tree and start it, usable on return
verify.sh doctor                           is this run worth driving?
verify.sh resp <node> [command...]         redis-cli; no command reads lines from stdin
verify.sh http <node> <METHOD> <path> [body]
verify.sh grpc <node> get|put|delete|health [key] [value]
verify.sh cli <args...>                    run the built kvs binary (10s limit)
verify.sh leader                           wait for a leader, print its node number
verify.sh stop <node> [TERM|KILL] / start <node>
verify.sh down                             stop this run's nodes, keep evidence, drop the rest
Env: KVS_VERIFY_RUN, KVS_VERIFY_PORT, KVS_VERIFY_FEATURE, KVS_VERIFY_PASSWORD
USAGE
  [ "$cmd" = help ] || exit 2 ;;
esac
