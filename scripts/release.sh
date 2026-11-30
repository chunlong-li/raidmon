#!/usr/bin/env bash
# 发版：打三端在线更新包 → 发到自建网关 → 公网校验
#
# 用法（版本号铁律见 skills/version-and-release）：
#   bash scripts/release.sh                     # 发正式版：读 VERSION，更新 <网关>/latest.json
#   bash scripts/release.sh --beta 1.0.8.1130.1 # 发测试版：只写 <网关>/beta/，不动正式版
#   bash scripts/release.sh --clean-beta        # 发正式版后清空测试版通道
#
# 铁律提醒：
#   · 正式版 x.y.z：未经用户明确要求只递增第三段；测试性迭代一律走 --beta
#   · 测试版 x.y.z.mmdd.n：前三段必须是当前正式版号，mmdd 是出包当天
#
# 环境变量：
#   RAIDMON_GW      网关包目录（默认 /vol1/1000/Docker/gateway/packages/raidmon）
#   RAIDMON_GW_URL  公网/反代地址前缀（默认 https://zupu-update.lijiacore.com:4440/raidmon）
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GW="${RAIDMON_GW:-/vol1/1000/Docker/gateway/packages/raidmon}"
GW_URL="${RAIDMON_GW_URL:-https://zupu-update.lijiacore.com:4440/raidmon}"
STABLE_VER="$(tr -d ' \n\r' < "$ROOT/VERSION")"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

MODE=stable
VER="$STABLE_VER"
CLEAN_BETA=0

# 独立用法：只清空测试版通道
if [ "${1:-}" = "--clean-beta" ]; then
  if [ -d "$GW/beta" ]; then rm -rf "$GW/beta"; echo "已清空测试版通道：$GW/beta"; else echo "测试版通道本来就是空的"; fi
  exit 0
fi
while [ $# -gt 0 ]; do
  case "$1" in
    --beta)
      MODE=beta
      shift
      VER="${1:-}"
      [ -n "$VER" ] || { echo "用法：release.sh --beta <x.y.z.mmdd.n>"; exit 1; }
      shift
      ;;
    --clean-beta) CLEAN_BETA=1; shift;;
    --help|-h)
      sed -n '2,20p' "$0"; exit 0;;
    *) echo "未知参数：$1"; exit 1;;
  esac
done

cd "$ROOT"

if [ "$MODE" = beta ]; then
  # 校验：四段 = <当前正式版>.<mmdd>.<n>
  if ! printf '%s' "$VER" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]{4}\.[0-9]+$'; then
    echo "✗ 测试版号格式应为 x.y.z.mmdd.n，例如 ${STABLE_VER}.1130.1"; exit 1
  fi
  if [ "${VER%.*.*}" != "$STABLE_VER" ]; then
    echo "✗ 测试版前三位必须是当前正式版号（$STABLE_VER），收到 $VER"; exit 1
  fi
  OUT_DIR="$GW/beta"
  MANIFEST="$OUT_DIR/latest.json"
  VERIFY_URL="$GW_URL/beta/latest.json"
  CHANNEL_NOTE="测试版（只发 beta 通道，不影响正式版）"
else
  OUT_DIR="$GW"
  MANIFEST="$GW/latest.json"
  VERIFY_URL="$GW_URL/latest.json"
  CHANNEL_NOTE="正式版"
fi
mkdir -p "$OUT_DIR"

echo "== 1/4 编译 v$VER（三平台，$CHANNEL_NOTE） =="
build() {
  local goos="$1" goarch="$2" plat="$3" name="$4"
  mkdir -p "$WORK/$plat"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.Version=$VER" -o "$WORK/$plat/$name" .
  echo "   $plat/$name  $(stat -c%s "$WORK/$plat/$name" | numfmt --to=iec)"
}
build linux   amd64 linux-amd64   raidmon
build linux   arm64 linux-arm64   raidmon
build windows amd64 windows-amd64 raidmon.exe

echo "== 2/4 打在线更新包（只含二进制） =="
for plat in linux-amd64 linux-arm64 windows-amd64; do
  bin="raidmon"; [ "$plat" = windows-amd64 ] && bin="raidmon.exe"
  ( cd "$WORK/$plat" && rm -f "$OUT_DIR/raidmon-v$VER-$plat.zip" && zip -q "$OUT_DIR/raidmon-v$VER-$plat.zip" "$bin" )
  echo "   $(basename "$OUT_DIR/raidmon-v$VER-$plat.zip")  $(stat -c%s "$OUT_DIR/raidmon-v$VER-$plat.zip" | numfmt --to=iec)"
done

echo "== 3/4 写 $(basename "$MANIFEST") =="
# 测试版不写更新日志正文（只记一句话），正式版带 changelog
if [ "$MODE" = beta ]; then
  NOTES="测试版 v$VER（仅供本机/内测，不影响正式版通道）"
else
  NOTES="$(cat changelog.md)"
fi
NOTES="$NOTES" python3 - "$OUT_DIR" "$VER" <<'PY'
import sys, json, hashlib, os, datetime
out_dir, ver = sys.argv[1], sys.argv[2]
pkgs = {}
for plat in ("linux-amd64", "linux-arm64", "windows-amd64"):
    fn = f"raidmon-v{ver}-{plat}.zip"
    p = os.path.join(out_dir, fn)
    pkgs[plat] = {"url": fn, "size": os.path.getsize(p),
                  "sha256": hashlib.sha256(open(p, 'rb').read()).hexdigest()}
man = {"version": f"v{ver}", "notes": os.environ.get("NOTES", ""),
       "releaseAt": datetime.date.today().isoformat(), "packages": pkgs}
open(os.path.join(out_dir, 'latest.json'), 'w', encoding='utf-8').write(
    json.dumps(man, ensure_ascii=False, indent=2))
print("   " + json.dumps({k: {"size": v["size"], "sha": v["sha256"][:12]} for k, v in pkgs.items()}, ensure_ascii=False))
PY
chmod 644 "$OUT_DIR"/*

# 只保留当前版本的包（旧的挪走；测试版直接删，正式版进 history/）
for f in "$OUT_DIR"/raidmon-v*.zip; do
  [ -e "$f" ] || continue
  case "$(basename "$f")" in *"v$VER-"*) continue;; esac
  if [ "$MODE" = beta ]; then
    rm -f "$f" && echo "   清理旧测试包: $(basename "$f")"
  else
    mkdir -p "$GW/history"; mv "$f" "$GW/history/" && echo "   旧包归档: $(basename "$f")"
  fi
done

echo "== 4/4 公网校验 =="
fail=0
code=$(curl -sk -o "$WORK/latest.json" -w '%{http_code}' "$VERIFY_URL") || code=000
echo "   $(basename "$VERIFY_URL")  HTTP $code"
[ "$code" = "200" ] || fail=1
for plat in linux-amd64 linux-arm64 windows-amd64; do
  c=$(curl -sk -r 0-1023 -o /dev/null -w '%{http_code}' "$GW_URL/$([ "$MODE" = beta ] && echo beta/)raidmon-v$VER-$plat.zip") || c=000
  # 正式网关支持 Range（206）；简单静态服务器会退化成 200，都算通
  echo "   $plat  Range HTTP $c"
  case "$c" in 200|206) ;; *) fail=1;; esac
done
python3 - "$OUT_DIR" "$WORK/latest.json" <<'PY'
import sys, json, hashlib, os
out_dir, man_path = sys.argv[1], sys.argv[2]
man = json.load(open(man_path))
bad = 0
for plat, p in man["packages"].items():
    local = os.path.join(out_dir, p["url"])
    h = hashlib.sha256(open(local, 'rb').read()).hexdigest()
    ok = h == p["sha256"] and os.path.getsize(local) == p["size"]
    print(f"   {plat}  sha256 {'一致' if ok else '不一致！'}")
    bad += 0 if ok else 1
sys.exit(1 if bad else 0)
PY
[ $fail = 0 ] || { echo "!! 校验失败"; exit 1; }

if [ "$CLEAN_BETA" = 1 ]; then
  echo "== 清空测试版通道 =="
  rm -rf "$GW/beta" && echo "   已删除 $GW/beta"
fi

echo "== 完成：v$VER（$CHANNEL_NOTE）→ $VERIFY_URL =="
[ "$MODE" = stable ] && echo "   提醒：正式版发完如不需要测试通道，可再跑一次 release.sh --clean-beta"
