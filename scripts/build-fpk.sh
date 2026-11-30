#!/usr/bin/env bash
# 打 fnOS 原生安装包（.fpk）—— x86 与 arm 各一个
#
# 用法：bash scripts/build-fpk.sh [版本号]
#   fpk 只在**正式发版**时打包，版本号就是项目根 VERSION（x.y.z）；
#   测试迭代走网关 beta 通道（scripts/release.sh --beta），不单独出 fpk
# 产物（与族谱同布局）：
#   /vol1/1000/安装包/raidmon/Linux/raidmon-<版本>-fnos.fpk
#   /vol1/1000/安装包/raidmon/arm/raidmon-<版本>-arm64-fnos.fpk
#
# 遵循 skills/familytree-release 的 fpk 规矩：
#   · 一律用官方 `fnpack build`，不手工 tar
#   · 顶层只允许：ICON.PNG ICON_256.PNG app.tgz manifest cmd/ config/ wizard/
#   · ICON.PNG=64×64、ICON_256.PNG=256×256
#   · 声明 desktop_uidir=ui → app.tgz 里必须有 ui/config 与 ui/images/
#   · checksum = md5(app.tgz)，checkport=false
#   · 原生二进制 + run-as=root（要读 /dev/megaraid_sas_ioctl_node）
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VER="${1:-$(tr -d ' \n\r' < "$ROOT/VERSION")}"
if ! printf '%s' "$VER" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo "✗ fpk 版本号必须是 x.y.z 三段（fnpack 限制），收到：$VER"
  echo "  fpk 只随正式版出；测试迭代用 scripts/release.sh --beta，不要出 fpk。"
  exit 1
fi
OUT="${RAIDMON_FPK_OUT:-/vol1/1000/安装包/raidmon}"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# ---------------------------------------------------------------- 图标
make_icons() {
  local dir="$1"
  # 不依赖 PIL/ImageMagick：纯 Python 画 64/256 的 PNG（RGB）
  python3 - "$dir" <<'ICONPY'
import sys, os, zlib, struct
out = sys.argv[1]

def png(size, path):
    W = H = size
    bg = (20, 28, 38)
    dark = (10, 14, 19)
    bar1 = (47, 129, 247)
    bar2 = (90, 108, 128)
    ok = (63, 185, 80)
    img = [[bg for _ in range(W)] for _ in range(H)]
    r = int(W * 0.22)

    def in_round(x, y):
        if r <= x < W - r:
            return True
        if r <= y < H - r:
            return True
        cx = r if x < r else W - r - 1
        cy = r if y < r else H - r - 1
        return (x - cx) ** 2 + (y - cy) ** 2 <= r * r

    for y in range(H):
        for x in range(W):
            if not in_round(x, y):
                img[y][x] = dark

    bw, bh = int(W * 0.46), max(2, int(W * 0.13))
    x0 = int(W * 0.27)
    for i, yy in enumerate((0.30, 0.45, 0.60)):
        y0 = int(H * yy)
        for y in range(y0, min(H, y0 + bh)):
            for x in range(x0, min(W, x0 + bw)):
                img[y][x] = bar1 if i == 0 else bar2

    y0 = int(H * 0.75)
    for y in range(y0, min(H, y0 + max(1, int(W * 0.04)))):
        for x in range(x0, min(W, x0 + bw)):
            img[y][x] = ok

    raw = b"".join(b"\x00" + b"".join(bytes(px) for px in row) for row in img)

    def chunk(tag, data):
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)

    out = b"\x89PNG\r\n\x1a\n"
    out += chunk(b"IHDR", struct.pack(">IIBBBBB", W, H, 8, 2, 0, 0, 0))
    out += chunk(b"IDAT", zlib.compress(raw, 9))
    out += chunk(b"IEND", b"")
    open(path, "wb").write(out)

png(64, os.path.join(sys.argv[1], "ICON.PNG"))
png(256, os.path.join(sys.argv[1], "ICON_256.PNG"))
png(64, os.path.join(sys.argv[1], "icon_64.png"))
png(256, os.path.join(sys.argv[1], "icon_256.png"))
ICONPY
}

# ---------------------------------------------------------------- cmd 脚本
write_cmds() {
  local d="$1"
  mkdir -p "$d"
  cat > "$d/main" <<'SH'
#!/bin/bash
# raidmon 启停：带守护循环——在线更新会让进程退出一次，这里 2 秒后拉起新版本。
LOG="${TRIM_PKGVAR}/info.log"
PIDF="${TRIM_PKGVAR}/supervisor.pid"
STOPF="${TRIM_PKGVAR}/stop.flag"
DATA="${TRIM_PKGVAR}/data"
PORT=8899
if [ -r "${TRIM_PKGETC}/config.env" ]; then
  . "${TRIM_PKGETC}/config.env"
  [ -n "${wizard_port:-}" ] && PORT="${wizard_port}"
fi
log() { echo "$(date '+%F %T') - $1" >> "${LOG}"; }
pick_bin() {
  # 优先运行时目录，且必须和更新器写入的路径一致（数据目录下的 runtime/），
  # 否则在线更新装好的新版本永远不会被拉起。
  if [ -x "${TRIM_PKGVAR}/data/runtime/raidmon" ]; then echo "${TRIM_PKGVAR}/data/runtime/raidmon"
  elif [ -x "${TRIM_PKGVAR}/runtime/raidmon" ]; then echo "${TRIM_PKGVAR}/runtime/raidmon"
  else echo "${TRIM_APPDEST}/raidmon"; fi
}
running() { [ -f "${PIDF}" ] && kill -0 "$(cat "${PIDF}")" 2>/dev/null; }

start() {
  running && return 0
  mkdir -p "${DATA}"
  rm -f "${STOPF}"
  BIN="$(pick_bin)"
  log "启动 raidmon（端口 ${PORT}，二进制 ${BIN}）"
  nohup bash -c '
    while [ ! -f "'"${STOPF}"'" ]; do
      RAIDMON_DATA_DIR="'"${DATA}"'" "'"${BIN}"'" -listen :"'"${PORT}"'" -storcli "'"${TRIM_APPDEST}/storcli64"'" >> "'"${LOG}"'" 2>&1
      echo "$(date "+%F %T") - 进程退出，2 秒后重启" >> "'"${LOG}"'"
      sleep 2
    done
  ' >> "${LOG}" 2>&1 &
  echo $! > "${PIDF}"
  sleep 1
  running
}

stop() {
  touch "${STOPF}"
  if [ -f "${PIDF}" ]; then
    p="$(cat "${PIDF}")"
    pkill -TERM -P "$p" 2>/dev/null
    kill -TERM "$p" 2>/dev/null
    sleep 1
    pkill -KILL -P "$p" 2>/dev/null
    kill -KILL "$p" 2>/dev/null
    rm -f "${PIDF}"
  fi
  pkill -f "${TRIM_APPDEST}/raidmon" 2>/dev/null
  pkill -f "${TRIM_PKGVAR}/runtime/raidmon" 2>/dev/null
  log "已停止"
  return 0
}

case "$1" in
  start)  start ;;
  stop)   stop ;;
  status) if running; then exit 0; else exit 3; fi ;;
  *) exit 1 ;;
esac
SH
  cat > "$d/install_init" <<'SH'
#!/bin/bash
mkdir -p "${TRIM_PKGETC}" "${TRIM_PKGVAR}/data" "${TRIM_PKGVAR}/runtime"
CONF="${TRIM_PKGETC}/config.env"
[ -f "$CONF" ] || { echo 'wizard_port=8899' > "$CONF"; chmod 644 "$CONF"; }
exit 0
SH
  cat > "$d/install_callback" <<'SH'
#!/bin/bash
d="$(dirname "$0")"
"$d/main" start >/dev/null 2>&1 || true
exit 0
SH
  cat > "$d/config_init" <<'SH'
#!/bin/bash
CONF="${TRIM_PKGETC}/config.env"
printf '{'
first=1
if [ -r "$CONF" ]; then
  while IFS='=' read -r k v; do
    case "$k" in ''|\#*) continue;; esac
    [ "$first" = 1 ] || printf ','
    first=0
    printf '"%s":"%s"' "$k" "$v"
  done < "$CONF"
fi
[ "$first" = 1 ] && printf '"wizard_port":"8899"'
printf '}\n'
SH
  cat > "$d/config_callback" <<'SH'
#!/bin/bash
d="$(dirname "$0")"
"$d/main" stop >/dev/null 2>&1 || true
sleep 1
"$d/main" start >/dev/null 2>&1 || true
exit 0
SH
  cat > "$d/upgrade_init" <<'SH'
#!/bin/bash
d="$(dirname "$0")"
"$d/main" stop >/dev/null 2>&1 || true
exit 0
SH
  cat > "$d/upgrade_callback" <<'SH'
#!/bin/bash
d="$(dirname "$0")"
"$d/main" start >/dev/null 2>&1 || true
exit 0
SH
  cat > "$d/uninstall_init" <<'SH'
#!/bin/bash
d="$(dirname "$0")"
"$d/main" stop >/dev/null 2>&1 || true
exit 0
SH
  cat > "$d/uninstall_callback" <<'SH'
#!/bin/bash
exit 0
SH
  chmod 755 "$d"/*
}

# ---------------------------------------------------------------- 通用文件
write_wizard() {
  local d="$1"
  mkdir -p "$d"
  cat > "$d/install" <<'JSON'
[
  {
    "stepTitle": "服务设置",
    "items": [
      {
        "type": "text",
        "field": "wizard_port",
        "label": "面板端口",
        "initValue": "8899",
        "placeholder": "1024-65535，默认 8899",
        "rules": [
          { "required": true, "message": "请填写端口" },
          { "pattern": "^(102[4-9]|10[3-9][0-9]|1[1-9][0-9]{2}|[2-9][0-9]{3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])$", "message": "端口必须是 1024-65535" }
        ]
      }
    ]
  },
  {
    "stepTitle": "说明",
    "items": [
      { "type": "tips", "helpText": "默认只读：只查询阵列卡，不写任何配置。需要点灯/下线/卸载时，在面板「设置 → 维护模式」里打开。" },
      { "type": "tips", "helpText": "需要本机装有 LSI/Broadcom MegaRAID 卡（megaraid_sas 驱动）；无卡时面板会提示未发现控制器。" }
    ]
  }
]
JSON
  cat > "$d/config" <<'JSON'
[
  {
    "stepTitle": "服务设置",
    "items": [
      {
        "type": "text",
        "field": "wizard_port",
        "label": "面板端口",
        "initValue": "8899",
        "rules": [{ "required": true, "message": "请填写端口" }]
      }
    ]
  }
]
JSON
  chmod 644 "$d"/*
}

# ---------------------------------------------------------------- 单个平台打包
build_one() {
  local platform="$1" goarch="$2" storcli="$3" tag="$4"
  local W="$WORK/$tag"
  local APP="$W/app"
  mkdir -p "$APP/config" "$APP/ui/images" "$W/cmd" "$W/wizard" "$W/config"

  echo "== [$tag] 编译 raidmon v$VER（platform=$platform） =="
  CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" \
    go build -C "$ROOT" -trimpath -buildvcs=false -ldflags "-s -w -X main.Version=$VER" -o "$APP/raidmon" .
  chmod 755 "$APP/raidmon"
  install -m 0755 "$storcli" "$APP/storcli64"

  # 图标：顶层两份 + ui/images 两份
  make_icons "$W"
  mv "$W/icon_64.png" "$W/icon_256.png" "$APP/ui/images/"

  # privilege：必须 root（读 /dev/megaraid_sas_ioctl_node）
  local PRIV='{
  "defaults": {
    "run-as": "root"
  },
  "username": "raidmon",
  "groupname": "raidmon"
}'
  echo "$PRIV" > "$APP/config/privilege"
  echo '{}' > "$APP/config/resource"
  echo "$PRIV" > "$W/config/privilege"
  echo '{}' > "$W/config/resource"

  cat > "$APP/ui/config" <<'JSON'
{
  ".url": {
    "raidmon.Application": {
      "title": "RAID 监控",
      "desc": "LSI MegaRAID 阵列卡只读监控",
      "icon": "images/icon_{0}.png",
      "type": "iframe",
      "protocol": "http",
      "port": "${wizard_port}",
      "url": "/",
      "allUsers": true
    }
  }
}
JSON

  write_cmds "$W/cmd"
  write_wizard "$W/wizard"

  ( cd "$APP" && tar -czf "$W/app.tgz" . )
  local CS
  CS="$(md5sum "$W/app.tgz" | awk '{print $1}')"

  cat > "$W/manifest" <<EOF
appname               = raidmon
version               = $VER
display_name          = RAID 监控
desc                  = LSI/Broadcom MegaRAID 阵列卡只读监控（默认只读，可在设置里开启维护模式）：硬盘温度与健康、阵列/电池状态、中文事件日志、告警推送、在线更新；只查询不写卡。关于我们：本工具由业余爱好者独立开发维护，纯本地部署，数据只存在您自己的设备上。
platform              = $platform
source                = thirdparty
maintainer            = raidmon
maintainer_url        = https://zupu-update.lijiacore.com:4440/raidmon/
distributor           = raidmon
distributor_url       = https://zupu-update.lijiacore.com:4440/raidmon/
service_port          = 8899
ctl_stop              = true
checkport             = false
desktop_uidir         = ui
desktop_applaunchname = raidmon.Application
checksum              = $CS
EOF

  echo "== [$tag] fnpack build =="
  ( cd "$W" && fnpack build -d . ) | sed 's/^/   /'
  local FPK
  FPK="$(ls "$W"/*.fpk | head -1)"
  mkdir -p "$OUT"
  local dir="$OUT/Linux" name="raidmon-$VER-fnos.fpk"
  if [ "$tag" = arm ]; then dir="$OUT/arm"; name="raidmon-$VER-arm64-fnos.fpk"; fi
  mkdir -p "$dir"
  install -m 0644 "$FPK" "$dir/$name"
  echo "   → $dir/$name"
}

mkdir -p "$OUT"/{Linux,arm}
source "$ROOT/scripts/lib-notes.sh"
build_one x86 amd64 "$ROOT/bin/linux-amd64/storcli64" x86
build_one arm arm64 "$ROOT/bin/linux-arm64/storcli64" arm

# 同平台只保留最新版本：旧 fpk 归档到 history/
for f in "$OUT/Linux"/raidmon-*-fnos.fpk "$OUT/arm"/raidmon-*-fnos.fpk; do
  [ -e "$f" ] || continue
  case "$(basename "$f")" in *"-${VER}-"*) continue;; *"-${VER}.fpk"*) continue;; esac
  mkdir -p "$OUT/history"
  mv -f "$f" "$OUT/history/" && echo "   旧包归档: $(basename "$f")"
done

write_install_notes "$OUT/Linux" "$VER" x86
write_install_notes "$OUT/arm"   "$VER" arm

echo
echo "== 完成 =="
ls -lh "$OUT"/Linux "$OUT"/arm | sed 's/^/  /' | tail -14
