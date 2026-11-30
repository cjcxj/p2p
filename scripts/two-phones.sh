#!/usr/bin/env bash
# 两台手机的验收脚本（以双向跨隧道 ping 0% 丢包为地面真值判据，通知计数仅作辅助）：
#   1) 同房间接入后，拿到两台虚拟 IP 且双向 ping 均 0% 丢包；
#   2) 两台都退到后台 30 秒再回来，双向 ping 仍 0% 丢包；
#   3) 可选 --wifi：把 A 的 Wi-Fi 断 10 秒再开，60 秒内恢复到双向 ping 0% 丢包。
#
# 用法：
#   scripts/two-phones.sh <serialA> <serialB> [room] [server] [--wifi]
set -u

adb_() { MSYS_NO_PATHCONV=1 adb "$@"; }

A=""
B=""
ROOM="acc"
SERVER="175.178.155.56:8080"
DO_WIFI=0
for arg in "$@"; do
  case "$arg" in
    --wifi) DO_WIFI=1 ;;
    -*) echo "未知参数 $arg" >&2; exit 2 ;;
    *) if [ -z "$A" ]; then A=$arg; elif [ -z "$B" ]; then B=$arg; elif [ "$ROOM" = acc ]; then ROOM=$arg; else SERVER=$arg; fi ;;
  esac
done
[ -n "$A" ] && [ -n "$B" ] || { echo "用法: $0 <serialA> <serialB> [room] [server] [--wifi]" >&2; exit 2; }

FAIL=0
say() { printf '\n== %s\n' "$*"; }
ok()  { printf '   PASS  %s\n' "$*"; }
bad() { printf '   FAIL  %s\n' "$*"; FAIL=1; }

state_of() {
  adb_ -s "$1" shell 'dumpsys notification --noredact 2>/dev/null' \
    | tr -d '\r' \
    | grep -aE "android.title=.*P2P|android.text=String \((纯|虚拟)" \
    | sed -E 's/.*String \((.*)\)/\1/' | tr '\n' ' '
}

vip_of() {
  state_of "$1" | grep -oE '10\.[0-9]+\.[0-9]+\.[0-9]+' | head -n 1
}

ping_zero_loss() { # src_serial dst_vip
  local out
  out=$(adb_ -s "$1" shell "ping -c 3 -W 2 $2 2>&1" | tr -d '\r')
  printf '%s' "$out" | grep -qE '0% packet loss|0% loss'
}

both_ping_ok() { # vipA vipB
  ping_zero_loss "$A" "$2" && ping_zero_loss "$B" "$1"
}

wait_both_ping() { # vipA vipB limit
  local va=$1 vb=$2 limit=$3 waited=0
  while [ "$waited" -lt "$limit" ]; do
    if both_ping_ok "$va" "$vb"; then
      return 0
    fi
    sleep 2; waited=$((waited + 2))
  done
  return 1
}

join_room() { # device
  adb_ -s "$1" shell "am start -a android.intent.action.VIEW -d 'p2p://$SERVER/$ROOM'" >/dev/null 2>&1
  adb_ -s "$1" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
}

say "1/3 两台接入 #$ROOM 并等待双向 ping 0% 丢包"
join_room "$A"; join_room "$B"
VIP_A=""
VIP_B=""
for i in $(seq 1 30); do
  VIP_A=$(vip_of "$A")
  VIP_B=$(vip_of "$B")
  sa=$(state_of "$A"); sb=$(state_of "$B")
  printf '   [%02ds] A(%s): %s | B(%s): %s\n' $((i*2)) "${VIP_A:-?}" "$sa" "${VIP_B:-?}" "$sb"
  if [ -n "$VIP_A" ] && [ -n "$VIP_B" ] && [ "$VIP_A" != "$VIP_B" ] && both_ping_ok "$VIP_A" "$VIP_B"; then
    ok "双向 ping 0% 丢包（A=$VIP_A, B=$VIP_B）"; break
  fi
  [ "$i" -eq 30 ] && bad "60 秒内没有做到双向 ping 0% 丢包（A=${VIP_A:-none}, B=${VIP_B:-none}）"
  sleep 2
done

say "2/3 两台退到后台 30 秒，再回到前台：双向 ping 不许断"
adb_ -s "$A" shell 'input keyevent KEYCODE_HOME' >/dev/null 2>&1
adb_ -s "$B" shell 'input keyevent KEYCODE_HOME' >/dev/null 2>&1
sleep 30
adb_ -s "$A" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
adb_ -s "$B" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
sleep 8
sa=$(state_of "$A"); sb=$(state_of "$B")
printf '   A: %s\n   B: %s\n' "$sa" "$sb"
if [ -n "$VIP_A" ] && [ -n "$VIP_B" ] && both_ping_ok "$VIP_A" "$VIP_B"; then
  ok "后台一轮之后仍是双向 0% 丢包"
else
  bad "后台一轮之后双向 ping 丢包"
fi

if [ "$DO_WIFI" = 1 ]; then
  say "3/3 断开 A 的 Wi-Fi 10 秒再恢复"
  adb_ -s "$A" shell 'svc wifi disable'
  sleep 10
  adb_ -s "$A" shell 'svc wifi enable'
  if [ -n "$VIP_A" ] && [ -n "$VIP_B" ] && wait_both_ping "$VIP_A" "$VIP_B" 60; then
    ok "Wi-Fi 恢复后回到双向 0% 丢包（A: $(state_of "$A") | B: $(state_of "$B")）"
  else
    bad "Wi-Fi 恢复后 60s 内没有回到双向 0% 丢包（A: $(state_of "$A") | B: $(state_of "$B")）"
  fi
else
  say "3/3 跳过 Wi-Fi 断连测试（需要时加 --wifi）"
fi

say "结果"
if [ "$FAIL" = 0 ]; then echo "   ALL PASS"; else echo "   有失败项"; fi
exit "$FAIL"