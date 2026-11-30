#!/usr/bin/env bash
# 三端离线安装包：linux-amd64 / linux-arm64 / windows-amd64
# 版本号唯一来源：项目根 VERSION（铁律：正式版只递增第三段）
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VER="$(tr -d ' \n\r' < "$ROOT/VERSION")"
OUT_DIR="${RAIDMON_INS:-/vol1/1000/安装包/raidmon}"
source "$ROOT/scripts/lib-notes.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

cd "$ROOT"

echo "== 编译 raidmon v$VER（三平台） =="
build() {
  local goos="$1" goarch="$2" plat="$3" name="$4"
  mkdir -p "$WORK/$plat"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.Version=$VER" -o "$WORK/$plat/$name" .
  file "$WORK/$plat/$name" | sed 's/^/   /'
}
build linux   amd64 Linux   raidmon
build linux   arm64 arm     raidmon
build windows amd64 Windows raidmon.exe

# ---------------------------------------------------------------- Linux 包
stage_linux() {
  local plat="$1" storcli="$2"
  local d="$WORK/$plat/raidmon-v$VER"
  mkdir -p "$d/bin"
  install -m 0755 "$WORK/$plat/raidmon" "$d/raidmon"
  install -m 0755 "$storcli" "$d/bin/storcli64"
  install -m 0644 "$ROOT/README.md" "$d/README.md"
  install -m 0644 "$ROOT/VERSION" "$d/VERSION"
  install -m 0644 "$ROOT/changelog.md" "$d/changelog.md"
  install -m 0755 "$ROOT/entry.sh" "$d/entry.sh"
  install -m 0755 "$ROOT/scripts/install.sh" "$d/install.sh"
  # 包内 compose 用当前目录做构建上下文，解包即可 build
  sed 's|context: /vol1/1000/开发/raidmon|context: .|' "$ROOT/docker-compose.yml" > "$d/docker-compose.yml"
  # 包内 Dockerfile 只做运行镜像（不再编译）
  cat > "$d/Dockerfile" <<'DOCKERFILE'
# raidmon 运行镜像（包内已带编译好的二进制）
FROM alpine:3.21
RUN apk add --no-cache smartmontools tzdata ca-certificates && \
    cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime
WORKDIR /app
COPY raidmon /app/raidmon
COPY bin/storcli64 /app/storcli64
COPY entry.sh /app/entry.sh
ENV TZ=Asia/Shanghai
EXPOSE 8899
ENTRYPOINT ["/app/entry.sh"]
CMD ["-listen", ":8899", "-storcli", "/app/storcli64"]
DOCKERFILE
}
stage_linux Linux "$ROOT/bin/linux-amd64/storcli64"
stage_linux arm   "$ROOT/bin/linux-arm64/storcli64"

# ---------------------------------------------------------------- Windows 包
W="$WORK/Windows/raidmon-v$VER"
mkdir -p "$W/bin"
install -m 0755 "$WORK/Windows/raidmon.exe" "$W/raidmon.exe"
install -m 0644 "$ROOT/bin/windows-amd64/storcli64.exe" "$W/bin/storcli64.exe"
install -m 0644 "$ROOT/README.md" "$W/README.md"
install -m 0644 "$ROOT/VERSION" "$W/VERSION"
install -m 0644 "$ROOT/changelog.md" "$W/changelog.md"
cat > "$W/run.cmd" <<'CMD'
@echo off
chcp 65001 >nul
cd /d "%~dp0"
echo raidmon 面板: http://127.0.0.1:8899
echo 提示: 读取阵列卡需要「以管理员身份运行」
"%~dp0raidmon.exe" -listen :8899 -storcli "%~dp0bin\storcli64.exe"
pause
CMD

# ---------------------------------------------------------------- 打包
mkdir -p "$OUT_DIR"/{Linux,arm,Windows}
pack() {
  local plat="$1" archive="$2" kind="$3"
  rm -f "$OUT_DIR/$plat/$archive"
  if [ "$kind" = zip ]; then
    ( cd "$WORK/$plat" && zip -qr "$OUT_DIR/$plat/$archive" "raidmon-v$VER" )
  else
    tar -C "$WORK/$plat" -czf "$OUT_DIR/$plat/$archive" "raidmon-v$VER"
  fi
  chmod 644 "$OUT_DIR/$plat/$archive"
  ls -lh "$OUT_DIR/$plat/$archive" | awk '{print "  "$5"  "$9}'
}
echo "== 打离线安装包（Linux / arm / Windows 三个目录） =="
# 清掉历史命名（-windows-amd64.zip 之类的旧名），统一成族谱口径
rm -f "$OUT_DIR/Windows"/raidmon-v*-windows-amd64.zip
pack() {
  local plat="$1" archive="$2" kind="$3"
  rm -f "$OUT_DIR/$plat/$archive"
  if [ "$kind" = zip ]; then
    ( cd "$WORK/$plat" && zip -qr "$OUT_DIR/$plat/$archive" "raidmon-v$VER" )
  else
    tar -C "$WORK/$plat" -czf "$OUT_DIR/$plat/$archive" "raidmon-v$VER"
  fi
  chmod 644 "$OUT_DIR/$plat/$archive"
  ls -lh "$OUT_DIR/$plat/$archive" | awk '{print "  "$5"  "$9}'
}
pack Linux   "raidmon-v$VER-linux-amd64.tar.gz" tar
pack Linux   "raidmon-v$VER-linux-amd64.zip"    zip
pack arm     "raidmon-v$VER-linux-arm64.tar.gz" tar
pack arm     "raidmon-v$VER-linux-arm64.zip"    zip
pack Windows "raidmon-v$VER-Windows.zip"        zip

# 说明文件（fpk 那份由 build-fpk.sh 复用同一个库生成）
write_install_notes "$OUT_DIR/Linux" "$VER" x86
write_install_notes "$OUT_DIR/arm"   "$VER" arm

# 同平台旧包归档（只保留最新版本）
for plat in Linux arm Windows; do
  for f in "$OUT_DIR/$plat"/raidmon-v*-*; do
    [ -e "$f" ] || continue
    case "$(basename "$f")" in *"v$VER-"*) continue;; esac
    mkdir -p "$OUT_DIR/history/$plat"
    mv "$f" "$OUT_DIR/history/$plat/" && echo "  旧包归档: $(basename "$f")"
  done
done

echo "== 完成：$OUT_DIR =="
