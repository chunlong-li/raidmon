#!/usr/bin/env bash
# 下载 Broadcom 官方 StorCLI（Unified, v007.3811）并解出 Linux x86_64 的 storcli64。
# 只做只读工具的准备，不碰阵列卡。
set -euo pipefail

VER="007.3811.0000"
ZIP_SHA256="8487c1d099b451b2045e0d615cb081cba354891ee663cb30b621f2f51c94a40d"
URL="https://docs.broadcom.com/docs-and-downloads/host-bus-adapters/host-bus-adapters-common-files/sas_sata_nvme_12g_p39/STORCLI_SAS3.5_P39.zip"

OUT_DIR="${1:-$(cd "$(dirname "$0")/.." && pwd)/bin}"
mkdir -p "$OUT_DIR"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "下载 StorCLI $VER …"
curl -fsSL -o "$TMP/storcli.zip" "$URL"
echo "${ZIP_SHA256}  $TMP/storcli.zip" | sha256sum -c -

unzip -q -o "$TMP/storcli.zip" -d "$TMP/pkg"
RPM="$(find "$TMP/pkg" -path '*Linux/storcli-*.noarch.rpm' | head -1)"
[ -n "$RPM" ] || { echo "包里没找到 Linux rpm"; exit 1; }

PKG="$TMP/pkg/STORCLI_SAS3.5_P39/univ_viva_cli_rel/Unified_storcli_all_os"

# Linux x86_64（从 rpm 里取）
( cd "$TMP" && rpm2cpio "$RPM" | cpio -idm --quiet )
install -D -m 0755 "$TMP/opt/MegaRAID/storcli/storcli64" "$OUT_DIR/linux-amd64/storcli64"

# Linux arm64 / Windows：官方包内自带
mkdir -p "$TMP/arm" "$OUT_DIR/linux-arm64" "$OUT_DIR/windows-amd64"
unzip -q -o "$PKG/ARM/Linux/storcli64.zip" -d "$TMP/arm"
install -m 0755 "$TMP/arm/storcli64" "$OUT_DIR/linux-arm64/storcli64"
install -m 0644 "$PKG/Windows/storcli64.exe" "$OUT_DIR/windows-amd64/storcli64.exe"

echo "已安装："
ls -lh "$OUT_DIR"/linux-amd64/storcli64 "$OUT_DIR"/linux-arm64/storcli64 "$OUT_DIR"/windows-amd64/storcli64.exe | awk '{print "  "$5"  "$9}'
"$OUT_DIR/linux-amd64/storcli64" show 2>/dev/null | head -3 || true
