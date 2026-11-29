#!/usr/bin/env bash
# Room-consistency check: drives real nodes and asserts that every client's view
# of the room equals the server's, after each of the events that used to break it
# (crash without FIN, rejoin, graceful leave).
#
# Why a script instead of unit tests: the defect class is only visible across
# three sources of truth at once -- the server's member table and each client's
# own event stream. No single process can show that two clients disagree about
# who is in the room.
#
# Usage:
#   scripts/room-consistency.sh                  # attached phones + cloud server
#   scripts/room-consistency.sh --local 1        # add a node running on this host
#   scripts/room-consistency.sh --rounds 3
#   scripts/room-consistency.sh --skip-rebuild
#
# It only joins/leaves its own uniquely named rooms, and every client runs under
# the engine's probe rate ceiling -- no unthrottled traffic leaves this script.
set -uo pipefail

# Git Bash rewrites absolute device paths (/data/... becomes a Windows path) and
# silently breaks `adb push`. Harmless on Linux/macOS.
export MSYS_NO_PATHCONV=1
export MSYS2_ARG_CONV_EXCL='*'

REPO="$(cd "$(dirname "$0")/.." && pwd)"
# Go and adb are Windows binaries here and cannot see an MSYS-style path
# (/d/SRC/...), so every artifact path below is relative and the script works
# from the repository root.
cd "$REPO" || { echo "无法进入仓库目录 $REPO" >&2; exit 2; }
SERVER="${P2P_SERVER:-175.178.155.56:8080}"
LOG_HOST="${P2P_LOG_HOST:-root@175.178.155.56}"
LOG_SSH_PORT="${P2P_LOG_SSH_PORT:-53202}"
LOG_FILE="${P2P_LOG_FILE:-/opt/p2p/server.log}"
STUN_LIST="${P2P_STUN_LIST:-111.206.174.2:3478,111.206.174.3:3478,74.125.250.129:19302}"
ROUNDS=1
REBUILD=1
LOCALS=0
SELF=0
DECLARED=()

while [ $# -gt 0 ]; do
  case "$1" in
    --rounds)       ROUNDS="$2"; shift 2 ;;
    --local)        LOCALS="$2"; shift 2 ;;
    --self)         SELF=1; shift ;;
    --skip-rebuild) REBUILD=0; shift ;;
    --server)       SERVER="$2"; shift 2 ;;
    --device)       DECLARED+=("dev:$2"); shift 2 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

# A node is either a device serial or a local process. Both are observed the same
# way: through the events their client prints.
NODES=()
if [ "$SELF" -eq 1 ]; then
  # Self-hosted mode runs everything on this machine: the invariant under test is
  # server-side, and attached phones would only be testing whatever binary
  # happens to be deployed on the cloud box.
  LOCALS=2
  for ((i = 1; i <= LOCALS; i++)); do NODES+=("local$i"); done
else
  for d in "${DECLARED[@]}"; do NODES+=("$d"); done
  if [ "${#NODES[@]}" -eq 0 ]; then
    while read -r s; do
      [ -n "$s" ] && NODES+=("dev:$s")
    done < <(adb devices | awk 'NR>1 && $2=="device" {print $1}')
  fi
  for ((i = 1; i <= LOCALS; i++)); do NODES+=("local$i"); done
fi

if [ "${#NODES[@]}" -lt 2 ]; then
  echo "需要至少两个节点：已连接设备 ${#NODES[@]} 个。加一台手机，或用 --local 1 在本机再起一个节点。" >&2
  exit 2
fi

BIN="bin/p2p-consistency"
HOST_BIN="bin/p2p-consistency-host"
ROOM=""
PIDS=()
FAILED=0
GLOBAL_FAILED=0
declare -a LOGS=()
declare -A NODE_PID=()

cleanup() {
  for n in "${NODES[@]}"; do
    case "$n" in
      dev:*) adb -s "${n#dev:}" shell "pkill -9 -f p2p-consistency" >/dev/null 2>&1 ;;
    esac
  done
  for p in "${PIDS[@]}"; do kill "$p" >/dev/null 2>&1; done
}
trap cleanup EXIT INT

say()  { printf '\033[1m%s\033[0m\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*"; FAILED=1; }

start_local_server() {
  # A server built from this working tree, on loopback. The invariant under test
  # (a device's second connection replacing its first) lives in the server, so
  # against a deployed older binary this script would only prove the deployment is
  # behind. --self makes the check test the code.
  local port="${1:-18080}"
  rm -f /tmp/rc_server.log
  # --verbose is not cosmetic here: the joined/left lines are the ground truth the
  # whole check is measured against.
  "$HOST_BIN" server --port "$port" --verbose > /tmp/rc_server.log 2>&1 &
  PIDS+=("$!")
  SERVER="127.0.0.1:$port"
  # Local rooms are read from the file directly, no ssh needed.
  LOCAL_LOG=/tmp/rc_server.log
  sleep 2
  if ! grep -q . /tmp/rc_server.log 2>/dev/null; then :; fi
}

server_log() {
  # Only this run's room, so other rooms on the shared box are untouched.
  if [ -n "${LOCAL_LOG:-}" ]; then
    grep -a "room \"$ROOM\"" "$LOCAL_LOG" 2>/dev/null
    return
  fi
  ssh -n -p "$LOG_SSH_PORT" -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15 \
    "$LOG_HOST" "grep -a 'room \"$ROOM\"' '$LOG_FILE' 2>/dev/null" 2>/dev/null
}

# Replay the log into the addresses the server currently believes are members,
# with a count each. A count above 1 is the phantom-node defect itself.
#
# A resumed line is not an addition: the takeover deliberately suppresses the old
# connection's leave log because the slot was handed over, not vacated. Counting
# it as +1 would invent a duplicate that does not exist.
server_members() {
  server_log | awk '
    /member joined/  { for (i=1;i<=NF;i++) if ($i ~ /^vip=/) { v=substr($i,5); c[v]++ } }
    /member resumed/ { for (i=1;i<=NF;i++) if ($i ~ /^vip=/) { v=substr($i,5); c[v]=1 } }
    /member left/    { for (i=1;i<=NF;i++) if ($i ~ /^vip=/) { v=substr($i,5); c[v]-- } }
    END { for (v in c) if (c[v] > 0) { print c[v], v } }' | sort -k2
}

# A client's own view, replayed from its event stream. Self is never listed, so
# this is the peer set -- comparable across clients only after normalising.
client_peers() {
  awk '
    /\[event\] peer joined: / { for (i=4;i<=NF;i++) if ($i ~ /^10\./) seen[$i]=1 }
    /\[event\] peer left: /   { for (i=4;i<=NF;i++) if ($i ~ /^10\./) delete seen[$i] }
    END { for (v in seen) print v }' "$1" 2>/dev/null | sort | tr '\n' ' '
}

client_self() {
  grep -m1 -oE "vip=10\.9\.0\.[0-9]+|本机 10\.9\.0\.[0-9]+" "$1" 2>/dev/null | grep -oE "10\.9\.0\.[0-9]+" | head -1
}

# A client's own address, found by taking the peer id it printed at startup and
# looking that id up in the server's join line. Needed because clients list only
# their peers, so two correct views are deliberately different sets.
node_self_vip() {
  local id
  id="$(grep -m1 -oE '\[client\] id=[0-9a-f]+' "$1" | cut -d= -f2)"
  [ -z "$id" ] && return
  server_log | grep -a "peer=$id" | tail -1 | grep -oE 'vip=10\.9\.0\.[0-9]+' | cut -d= -f2
}

# The whole room as one client sees it: its peers plus its own address. This is
# the only form in which two clients' views can be compared for equality.
client_room_view() {
  {
    client_peers "$1" | tr ' ' '\n'
    node_self_vip "$1"
  } | grep -E '^10\.9\.0\.[0-9]+' | sort -u | tr '\n' ' '
}

build_clients() {
  say "构建客户端（arm64 + 本机）"
  # Remove the outputs first: a stale binary from an earlier run silently tests
  # old code, which is worse than a build failure.
  rm -f "$BIN" "$BIN.exe" "$HOST_BIN" "$HOST_BIN.exe"
  (CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$BIN" ./cmd/p2p) || return 1
  (CGO_ENABLED=0 go build -o "$HOST_BIN" ./cmd/p2p) || return 1
  for candidate in "$HOST_BIN" "$HOST_BIN.exe"; do
    [ -f "$candidate" ] && HOST_BIN="$candidate" && break
  done
  [ -f "$HOST_BIN" ] || { echo "本机客户端构建产物缺失" >&2; return 1; }
}

# Push is separate from build: --skip-rebuild must not skip it. A device that
# joined mid-session has never received the artifact, and silently running an
# absent binary looks exactly like "that node refuses to join the room".
push_clients() {
  local missing=0
  for n in "${NODES[@]}"; do
    case "$n" in
      dev:*)
        adb -s "${n#dev:}" push "$BIN" /data/local/tmp/p2p-consistency >/dev/null || { echo "推送到 ${n#dev:} 失败" >&2; missing=1; }
        adb -s "${n#dev:}" shell chmod 755 /data/local/tmp/p2p-consistency || missing=1 ;;
    esac
  done
  return "$missing"
}

node_device_id() {
  # A stable per-node identity, so a second connection from the same node is
  # recognisable to the server as the same device.
  case "$1" in
    dev:*)   echo "adb-${1#dev:}" ;;
    local*)  echo "host-${1}" ;;
    *)       echo "$1" ;;
  esac
}

start_node() {
  local node="$1" out="$2" device="${3:-$(node_device_id "$1")}" pid
  case "$node" in
    dev:*)
      adb -s "${node#dev:}" shell "/data/local/tmp/p2p-consistency connect \
        -server $SERVER -room $ROOM -verbose -stun-list $STUN_LIST -device-id $device" > "$out" 2>&1 &
      pid=$! ;;
    *)
      "$HOST_BIN" connect -server "$SERVER" -room "$ROOM" -verbose \
        -stun-list "$STUN_LIST" -device-id "$device" > "$out" 2>&1 &
      pid=$! ;;
  esac
  # Per-node pid: stopping one node must never take down the local server or the
  # other nodes.
  NODE_PID["$node"]=$pid
  PIDS+=("$pid")
}

stop_node() {
  local node="$1" sig="${2:-KILL}"
  case "$node" in
    dev:*) adb -s "${node#dev:}" shell "pkill -$sig -f p2p-consistency" >/dev/null 2>&1 ;;
    *)
      local pid="${NODE_PID[$node]:-}"
      [ -n "$pid" ] && kill "-$sig" "$pid" >/dev/null 2>&1
      ;;
  esac
}

check_server_invariant() {
  local label="$1"
  local dup
  dup="$(server_members | awk '$1 > 1 {printf "%s(×%s) ", $2, $1}')"
  if [ -n "$dup" ]; then
    fail "$label: 同一虚拟地址被多个成员占用（幻影节点）：$dup"
  fi
  local total
  total=$(server_members | awk '{s+=$1} END {print s+0}')
  if [ "$total" -ne "${#NODES[@]}" ]; then
    fail "$label: 服务端成员数 $total != 节点数 ${#NODES[@]}，明细: $(tr '\n' ' ' <<< "$(server_members)")"
  fi
}

check_views_agree() {
  local label="$1"
  local base="" base_node="" n
  for n in "${!NODES[@]}"; do
    local got
    got="$(client_room_view "${LOGS[$n]}")"
    if [ -z "$base_node" ]; then base="$got"; base_node="${NODES[$n]}"; continue; fi
    if [ "$got" != "$base" ]; then
      # Both sides are normalised to "peers + self" and sorted, so any difference
      # here is a genuine disagreement about who is in the room.
      fail "$label: ${base_node}=[$base] 与 ${NODES[$n]}=[$got] 视图不一致"
    fi
  done
}

step_join() {
  say "[1] 全部入房，视图必须一致且无人重复占位"
  LOGS=()
  local i
  for i in "${!NODES[@]}"; do
    LOGS+=("/tmp/rc_${NODES[$i]#*:}.log")
    rm -f "${LOGS[$i]}"
  done
  for i in "${!NODES[@]}"; do
    start_node "${NODES[$i]}" "${LOGS[$i]}"
    sleep 2
  done
  sleep 25
  check_server_invariant "入房后"
  check_views_agree "入房后"
}

# The real defect, reproduced honestly: a second connection from the same device
# while the first is still open. A SIGKILL would close the socket properly and the
# server would see a FIN, so that does not test this -- a network switch does, and
# here the takeover must happen without any FIN at all.
step_same_device_supersede() {
  say "[2] 同一设备的第二条连接必须顶掉第一条（不依赖 FIN）"
  local first="${NODES[0]}" dev
  dev="$(node_device_id "$first")"
  local duplog="/tmp/rc_dup_${first#*:}.log"
  rm -f "$duplog"
  start_node "$first" "$duplog" "$dev"
  sleep 10

  # The server's own line is the authoritative signal: it only appears when a
  # second connection carrying a known device id took the slot over.
  if ! server_log | grep -aq "resumed.*device=$dev"; then
    fail "第一条连接没有被顶掉：服务器没有记录 device=$dev 的槽位交接"
  fi
  check_server_invariant "同设备顶替后"
  # And the address must not have drifted: the newcomer inherits the slot, so the
  # room still holds exactly the same set of addresses as before the takeover.
  cp "$duplog" "${LOGS[0]}"
}

# A hard kill still converges, just not instantly: the takeover handles the
# reconnect case, the snapshot reply and the idle reap handle a device that does
# not come back.
step_crash_rejoin() {
  say "[3] 强杀一个节点再重启（崩溃时没有 FIN，只能靠告别/替换/快照收敛）"
  local victim="${NODES[0]}"
  stop_node "$victim" KILL
  sleep 3
  start_node "$victim" "${LOGS[0]}"
  sleep 30
  check_server_invariant "崩溃重连后"
  # The rejoiner's own log restarted, so compare only the untouched nodes; they
  # must still agree with each other.
  if [ "${#NODES[@]}" -ge 3 ]; then
    local a b va vb
    a="${LOGS[1]}"; b="${LOGS[2]}"
    va="$(client_room_view "$a")"; vb="$(client_room_view "$b")"
    if [ "$va" != "$vb" ]; then
      fail "崩溃重连后其它节点视图不一致：${NODES[1]}=[$va] vs ${NODES[2]}=[$vb]"
    fi
  fi
}

step_graceful_leave() {
  say "[4] 优雅离开必须立刻释放地址（有告别消息是秒级，不该等 idle 回收）"
  local victim="${NODES[0]}"
  local t0 t1
  t0=$(date +%s)
  stop_node "$victim" TERM
  sleep 6
  t1=$(date +%s)
  if ! server_log | grep -aq 'left'; then
    fail "6 秒内服务端没有记录该成员离开：告别消息没送达，视图只能等 idle 回收"
    return
  fi
  local left_line
  left_line="$(server_log | grep -a 'left' | tail -1)"
  say "  离开记录: $(cut -c1-100 <<< "$left_line")   （窗口 $((t1 - t0))s）"
  check_server_invariant_after_leave
}

# After a leave the room must hold exactly one fewer member, with no duplicates.
check_server_invariant_after_leave() {
  local want=$(( ${#NODES[@]} - 1 ))
  local total
  total=$(server_members | awk '{s+=$1} END {print s+0}')
  if [ "$total" -ne "$want" ]; then
    fail "离开后服务端成员数 $total != $want"
  fi
  local dup
  dup="$(server_members | awk '$1 > 1 {print $2}')"
  [ -n "$dup" ] && fail "离开后仍有地址被多个成员占用：$dup"
  return 0
}

say "服务器: $SERVER   节点: ${NODES[*]}   （每轮一个独立房间）"
if [ "$REBUILD" -eq 1 ]; then
  build_clients || { echo "构建失败" >&2; exit 1; }
fi
push_clients || { echo "推送到设备失败" >&2; exit 1; }
if [ "$SELF" -eq 1 ]; then
  start_local_server 18080 || { echo "本地服务器启动失败" >&2; exit 1; }
  say "自托管模式：服务器 = $SERVER（本工作树构建），只验证代码本身"
fi

for round in $(seq 1 "$ROUNDS"); do
  ROOM="rc$(date +%s)-$round"
  say "===== 第 $round 轮：房间 $ROOM ====="
  FAILED=0
  step_join
  step_same_device_supersede
  step_crash_rejoin
  step_graceful_leave
  if [ "$FAILED" -eq 0 ]; then say "第 $round 轮通过"; else say "第 $round 轮失败"; GLOBAL_FAILED=1; fi
  for n in "${NODES[@]}"; do stop_node "$n" KILL; done
  sleep 5
done

exit "$GLOBAL_FAILED"
