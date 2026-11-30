#!/usr/bin/env bash
# 两台手机的验收脚本（唯一的"修好了"判据，不是单测、不是一条日志）：
#   1) 同房间接入后，两边都必须显示「直连 1/1」；
#   2) 两台都退到后台 30 秒再回来，链路不许断（通知里仍然是 直连 1/1）；
#   3) 可选 --wifi：把 A 的 Wi-Fi 断 10 秒再开，恢复后仍是 直连 1/1。
#
# 状态全部从**通知**读取（dumpsys notification），不依赖界面、不用 uiautomator，
# 因为现场最常坏的就是界面。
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

wait_direct() { # device seconds
  local d=$1 limit=$2 waited=0 st
  while [ "$waited" -lt "$limit" ]; do
    st=$(state_of "$d")
    if printf '%s' "$st" | grep -q '直连 1/1'; then return 0; fi
    sleep 2; waited=$((waited + 2))
  done
  return 1
}

join_room() { # device
  adb_ -s "$1" shell "am start -a android.intent.action.VIEW -d 'p2p://$SERVER/$ROOM'" >/dev/null 2>&1
  adb_ -s "$1" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
}

say "1/3 两台接入 #$ROOM 并等待「直连 1/1」"
join_room "$A"; join_room "$B"
for i in $(seq 1 30); do
  sa=$(state_of "$A"); sb=$(state_of "$B")
  printf '   [%02ds] A: %s | B: %s\n' $((i*2)) "$sa" "$sb"
  if printf '%s' "$sa" | grep -q '直连 1/1' && printf '%s' "$sb" | grep -q '直连 1/1'; then
    ok "两边都是 直连 1/1"; break
  fi
  [ "$i" -eq 30 ] && bad "60 秒内没有做到两边 直连 1/1"
  sleep 2
done

say "2/3 两台退到后台 30 秒，再回到前台：链路不许断"
adb_ -s "$A" shell 'input keyevent KEYCODE_HOME' >/dev/null 2>&1
adb_ -s "$B" shell 'input keyevent KEYCODE_HOME' >/dev/null 2>&1
sleep 30
adb_ -s "$A" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
adb_ -s "$B" shell 'input keyevent 224; monkey -p com.example.p2pdemo -c android.intent.category.LAUNCHER 1' >/dev/null 2>&1
sleep 8
sa=$(state_of "$A"); sb=$(state_of "$B")
printf '   A: %s\n   B: %s\n' "$sa" "$sb"
if printf '%s' "$sa" | grep -q '直连 1/1' && printf '%s' "$sb" | grep -q '直连 1/1'; then
  ok "后台一轮之后仍是 直连 1/1"
else
  bad "后台一轮之后链路变了"
fi

if [ "$DO_WIFI" = 1 ]; then
  say "3/3 断开 A 的 Wi-Fi 10 秒再恢复"
  adb_ -s "$A" shell 'svc wifi disable'
  sleep 10
  adb_ -s "$A" shell 'svc wifi enable'
  if wait_direct "$A" 60 && wait_direct "$B" 60; then
    ok "Wi-Fi 恢复后回到 直连 1/1"
  else
    bad "Wi-Fi 恢复后没有回到 直连 1/1（A: $(state_of "$A") | B: $(state_of "$B")）"
  fi
else
  say "3/3 跳过 Wi-Fi 断连测试（需要时加 --wifi）"
fi

say "结果"
if [ "$FAIL" = 0 ]; then echo "   ALL PASS"; else echo "   有失败项"; fi
exit "$FAIL"