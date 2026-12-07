#!/bin/sh
# Friday 更新安装器：由桌面壳在退出前拉起，等应用完全退出后替换 .app。
#
# 参数：
#   $1 BUNDLE      当前运行中的 Friday.app 路径（壳从 current_exe 推出）
#   $2 DMG         已下载并校验过的 dmg
#   $3 VERSION     期望的新版本（如 v0.7.9，与内核 --version 输出一致）
#   $4 BACKUP_DIR  旧包备份目录（数据目录 updates/backup）
#   $5 LOG         日志文件
#   $6 PID         桌面进程 pid（脚本等它退出）
#
# 失败回滚：复制/版本/签名任一步不通过，都把旧包挪回来并重新打开。
set -eu

BUNDLE=$1
DMG=$2
NEW=$3
BACKUP_DIR=$4
LOG=$5
PID=$6

mkdir -p "$(dirname "$LOG")"
exec >>"$LOG" 2>&1
say() { printf '[%s] %s\n' "$(date '+%F %T')" "$*"; }

MNT=""
MOVED=0
cleanup() {
  if [ -n "$MNT" ]; then
    hdiutil detach "$MNT" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

rollback() {
  trap - ERR INT TERM
  say "安装失败，开始回滚"
  if [ "$MOVED" = 1 ]; then
    rm -rf "$BUNDLE"
    if [ -d "$BACKUP_DIR/Friday.app" ]; then
      mv "$BACKUP_DIR/Friday.app" "$BUNDLE"
      say "已恢复旧版本：$BUNDLE"
    fi
  fi
  if [ -d "$BUNDLE" ]; then
    open "$BUNDLE" 2>/dev/null || true
  fi
  exit 1
}
trap rollback ERR INT TERM

say "等待 Friday 退出（pid=${PID}）"
while kill -0 "$PID" 2>/dev/null; do
  sleep 0.2
done
say "应用已退出"

MNT=$(mktemp -d /tmp/friday-dmg.XXXXXX)
say "挂载 $DMG"
hdiutil attach -nobrowse -readonly -mountpoint "$MNT" "$DMG" >/dev/null
[ -d "$MNT/Friday.app" ] || { say "dmg 中找不到 Friday.app"; false; }

mkdir -p "$BACKUP_DIR"
rm -rf "$BACKUP_DIR/Friday.app"
say "备份旧版本到 $BACKUP_DIR"
mv "$BUNDLE" "$BACKUP_DIR/Friday.app"
MOVED=1

say "复制新版本"
ditto "$MNT/Friday.app" "$BUNDLE"

GOT=$("$BUNDLE/Contents/MacOS/friday" --version 2>/dev/null || true)
if [ "$GOT" != "$NEW" ]; then
  say "版本不符：期望 ${NEW}，实际 ${GOT:-<空>}"
  false
fi
codesign --verify --deep --strict "$BUNDLE" || { say "新包签名校验失败"; false; }

hdiutil detach "$MNT" >/dev/null 2>&1 || true
MNT=""
xattr -dr com.apple.quarantine "$BUNDLE" 2>/dev/null || true
trap - ERR INT TERM
say "更新完成，重新打开"
open "$BUNDLE" 2>/dev/null || true
