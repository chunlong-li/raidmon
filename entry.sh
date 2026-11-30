#!/bin/sh
# 容器入口：优先跑在线更新下来的运行时二进制，没有就用镜像自带的那份。
# 在线更新只写 /data/runtime/raidmon，不重建镜像；删掉该文件即回退到镜像版本。
set -e
BIN=/app/raidmon
if [ -x /data/runtime/raidmon ]; then
  BIN=/data/runtime/raidmon
fi
exec "$BIN" "$@"
