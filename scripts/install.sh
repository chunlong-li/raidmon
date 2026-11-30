#!/usr/bin/env bash
# 部署到 /vol1/1000/Docker/raidmon 并注册 systemd 服务（需 root）
# 两种用法：
#   sudo bash install.sh            # 在解包目录里（有 raidmon / storcli64 / raidmon.service）
#   sudo bash scripts/install.sh    # 在源码仓库里（用 ./raidmon 和 ./bin/storcli64）
set -euo pipefail

[ "$(id -u)" = "0" ] || { echo "请用 root 运行：sudo bash $0"; exit 1; }
DIR="$(cd "$(dirname "$0")" && pwd)"
DST="/vol1/1000/Docker/raidmon"

pick() { for f in "$@"; do [ -f "$f" ] && { echo "$f"; return 0; }; done; return 1; }

BIN="$(pick "$DIR/raidmon" "$DIR/../raidmon" "$DIR/../bin/raidmon")" || { echo "找不到 raidmon 可执行文件"; exit 1; }
STORCLI="$(pick "$DIR/storcli64" "$DIR/bin/storcli64" "$DIR/../bin/linux-amd64/storcli64" "$DIR/../bin/storcli64")" || { echo "缺少 storcli64，先跑 scripts/fetch-storcli.sh"; exit 1; }
UNIT="$(pick "$DIR/raidmon.service" "$DIR/../deploy/raidmon.service")" || { echo "缺少 raidmon.service"; exit 1; }

mkdir -p "$DST"
install -m 0755 "$BIN" "$DST/raidmon"
install -m 0755 "$STORCLI" "$DST/storcli64"
install -m 0644 "$UNIT" /etc/systemd/system/raidmon.service

systemctl daemon-reload
systemctl enable raidmon >/dev/null
systemctl restart raidmon
sleep 1
systemctl --no-pager --lines=5 status raidmon || true
echo
echo "面板地址: http://$(hostname -I | awk '{print $1}'):8899"
