#!/usr/bin/env bash
# 安装包目录里的说明文件（供 build.sh / build-fpk.sh 复用）
# 用法：source scripts/lib-notes.sh; write_install_notes <目录> <版本> <架构标签>
write_install_notes() {
  local dir="$1" ver="$2" arch="$3"
  local machine_hint="x86_64（Intel / AMD 64 位）"
  local other="arm"
  if [ "$arch" = "arm" ]; then
    machine_hint="aarch64（ARM 64 位）"
    other="Linux"
  fi
  mkdir -p "$dir"

  cat > "$dir/安装说明.txt" <<TXT
============================================
  RAID 监控 raidmon v$ver · 安装包说明（$machine_hint）
============================================

【适用机型】$machine_hint
  SSH 执行  uname -m ：显示 x86_64 用 Linux 目录；显示 aarch64 用 arm 目录

【本目录内容】
  raidmon-v$ver-$( [ "$arch" = arm ] && echo arm64 || echo amd64 )-fnos.fpk
      飞牛 fnOS 原生套件（应用中心「手动安装」上传，或 appcenter-cli install-fpk）
  raidmon-v$ver-linux-$( [ "$arch" = arm ] && echo arm64 || echo amd64 ).tar.gz
      Docker 部署包（解压 -> docker compose up -d）
  raidmon-v$ver-linux-$( [ "$arch" = arm ] && echo arm64 || echo amd64 ).zip
      同上，ZIP 版（Windows 下载中转用）
  FPK安装说明.txt   fnOS 安装步骤
  安装说明.txt      本文件

【默认面板】http://<服务器IP>:8899 （安装时可改端口）
【环境要求】有 LSI/Broadcom MegaRAID 卡（megaraid_sas 驱动）；Docker 版需 Docker 20.10+
【只读说明】默认只查询阵列卡，不写任何配置；点灯/下线/卸载需在面板「设置 → 维护模式」里开启
【在线更新】面板「设置 → 检查更新」（走自建网关，替换运行时二进制，不动配置）
【数据目录】
  fpk 安装：/vol1/@appdata/raidmon/data/
  Docker  ：/vol1/1000/Docker/raidmon/data/
【卸载】应用中心卸载 fpk；Docker 版 docker compose down 后删目录
TXT

  cat > "$dir/FPK安装说明.txt" <<TXT
============================================
  RAID 监控 raidmon v$ver · 飞牛 fnOS 安装说明（$machine_hint）
============================================

【适用机型】$machine_hint（uname -m 查看）

方式一：应用中心手动安装（推荐）
  1. 打开飞牛 NAS 的「应用中心」
  2. 右上角「手动安装」
  3. 选择 raidmon-v$ver-$( [ "$arch" = arm ] && echo arm64 || echo amd64 )-fnos.fpk
  4. 向导里填面板端口（默认 8899），完成后桌面出现「RAID 监控」图标

方式二：SSH 命令行
  sudo appcenter-cli install-fpk /path/to/raidmon-v$ver-$( [ "$arch" = arm ] && echo arm64 || echo amd64 )-fnos.fpk

【安装后】
  面板：http://<NAS_IP>:8899
  数据：/vol1/@appdata/raidmon/data/（config.json / audit.jsonl / runtime/）
  日志：/vol1/@appdata/raidmon/info.log
  注意：本程序以 root 运行（读 /dev/megaraid_sas_ioctl_node 需要），由飞牛应用中心负责启停

【和 Docker 版二选一】
  两者都占 8899。装 fpk 前先  cd /vol1/1000/Docker/raidmon && docker compose down
  想回到 Docker 版：应用中心停用/卸载本应用，再 docker compose up -d
TXT
  cat > "$dir/docker镜像源.txt" <<'MIRROR'
============================================
  Docker 镜像源说明（可选）
============================================

本目录的 tar.gz / zip 是 Docker 部署包，镜像基于 alpine:3.21（含 smartmontools）。
如果拉官方源慢，可在宿主机配置镜像加速后再构建：

  1) 编辑 /etc/docker/daemon.json
     { "registry-mirrors": ["https://docker.xuanyuan.me", "https://docker.m.daocloud.io"] }
  2) systemctl restart docker
  3) cd raidmon-v<版本> && docker compose build && docker compose up -d

fpk 包不需要 Docker，与镜像源无关。
MIRROR
  chmod 644 "$dir/安装说明.txt" "$dir/FPK安装说明.txt" "$dir/docker镜像源.txt"
}
