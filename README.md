# raidmon —— LSI / Broadcom MegaRAID 阵列卡只读监控

给装了 MegaRAID（LSI）硬 RAID 卡的机器做的「硬盘信息 + 阵列状态 + 电池 + 事件日志」查看工具。
一个 Go 单文件二进制，内嵌网页面板，命令行也能直接出报告。

当前版本 **v1.0.4**：事件日志中文化、面板内设置（告警通道/更新源）、在线更新（含 Windows 更新器）、
三端安装包（Linux amd64 / Linux arm64 / Windows amd64）。

![面板](docs/panel.png)

- 目标机：飞牛 fnOS / Debian 12（实机：LSI MegaRAID SAS 9271-8i）
- 本机还有一套 LSI Storage Authority（LSA，Web 控制台在 `:2463`，`/opt/lsi`）——
  raidmon 与它互不干扰，只是更轻（单二进制 ~7MB 常驻 25MB 内存，LSA 是 Java 全家桶），
  数据同样来自 storcli，且只读。
- 运行身份：**root**（storcli / smartctl 需要）
- 依赖：`storcli64`（随包提供，Broadcom 官方 007.3811）、`smartctl`（可选，Debian 包 `smartmontools`）

## 维护模式（写操作，默认关闭）

默认行为仍是**只读**。设置页打开「维护模式」后，才允许下面这些操作，且每个动作都要**手输确认短语**，
服务端会再过一遍前置检查，并写入 `data/audit.jsonl` 审计日志。

| 操作 | 命令 | 前置检查 / 安全边界 |
|---|---|---|
| 定位点灯 | `start/stop locate` | 只动 LED，30 秒自动熄灭 |
| 安全移除未配置盘 | `start locate`（+可选 `set missing`） | 只允许**不在阵列里**的盘；成员盘会被拒绝并提示改用「下线」 |
| 成员盘下线 | `set offline` | 阵列必须冗余（RAID1/5/6/10/50/60）、当前健康、无重建/降级、下线后不低于该级别最少盘数；支持 `dryRun` 预检 |
| 卸载文件系统 | `umount` | 保护 `/`、`/boot`、`/usr`、`/var`、`/opt`、`/vol1`、`/vol2` 及其子路径、`dm-*/md*` 系统卷、各类虚拟文件系统；**容器模式只生成宿主命令，不执行** |

确认短语全中文、由服务端下发，前端要求手打、服务端逐字校验：

| 操作 | 确认短语示例 |
|---|---|
| 成员盘下线 | `确定下线16:0` |
| 未配置盘安全移除 | `确定移除16:3` |
| 卸载文件系统 | `确定卸载/mnt/usb` |
| 组建阵列 | `确定创建RAID6 16:3,16:6,16:7` |
| 清除旧配置后组建 | `确定清除旧配置并创建RAID6 …` |
| 导入旧阵列 | `确定导入旧阵列` |
| 清除外部配置 | `确定清除旧配置` |

## 赞助作者

面板右下/右侧悬浮按钮「赞助作者」，点开是双标签（收款码 / 加好友码）。

- **第一次打开自动弹一次**，之后不再自动弹（`localStorage` 键 `raidmon_sponsor_shown_v1`），只能点按钮打开
- 图片内嵌在二进制里（`web/sponsor/*.png`，由 `/sponsor/<name>.png` 提供），换成自己的同名文件重新编译即可
- 打印/导出时自动隐藏

## 采样策略（省电）

采集节奏按"有没有人在看页面 / 有没有开告警推送"自动切换，设置页可调：

| 状态 | 默认间隔 | 说明 |
|---|---|---|
| 页面打开中 | **60 秒** | 打开页面会先强制采集一次，之后按这个节奏 |
| 没开页面、但配了告警推送 | **600 秒（10 分钟）** | 推送通道指 webhook / ServerChan / SMTP 任一已填 |
| 没开页面、也没配推送 | **完全不采集** | 阵列卡查询会唤醒休眠盘，停采后盘才能按控制器策略停转（默认 30 分钟） |

只要 3 分钟内有过 `/api/status` 请求就算"有人在看"。改设置后立即生效，不用重启。

## 一致性校验（CC）

「虚拟磁盘 → 一致性校验…」：每个阵列一行，显示状态/进度/剩余时间，可启动或停止。

- 启动：`storcli /c0/v<N> start cc force`（未初始化的阵列只有带 `force` 才会真正开始）
- 停止：`storcli /c0/v<N> stop cc`
- **成败不看命令输出**（不同固件返回 `Description = None`），而是轮询 `show cc` 的状态有没有真的变成/退出「进行中」
- 面板打开时每 5 秒自动刷新进度；关掉不影响后台校验

接口：`GET /api/maintenance/cc-status`、`POST /api/maintenance/cc {vd,op:"start"|"stop",confirm}`。

## 配置备份 / 导出

面板「虚拟磁盘」右上角两个按钮：

- **导出配置** → `.bin`（`storcli /c0 get config file=` 生成的原始配置，可用
  `storcli /c0 set config file=...` 恢复；换卡/重装前先导一份）
- **导出摘要** → `.txt`（控制器/阵列/硬盘/电池的可读快照，只读留存）

接口：`GET /api/config/export?format=bin|txt`。

> 容器内看不到宿主挂载点、也没有宿主 mount 权限，所以 `umount` 在容器里只给命令、由你在宿主机终端执行；
> 想让面板直接卸载，用裸机（systemd）方式部署。

审计日志：`/data/audit.jsonl`（设置页可看最近 20 条，`GET /api/audit?limit=N` 可取更多）。

## 只读安全说明（重要）

本工具的采集路径只有以下几类**查询**命令，不会改变阵列卡任何状态：

| 用途 | 命令 |
| --- | --- |
| 控制器 + VD/PD/电池概览 | `storcli /c0 show all J` |
| 每块物理盘状态/温度/错误计数 | `storcli /c0 /eall /sall show all J` |
| 最近事件（自上次关机） | `storcli /c0 show events type=sinceshutdown` |
| 日志序号信息 | `storcli /c0 show eventloginfo` |
| 全量事件/终端日志（点导出才跑） | `storcli /c0 show events`、`... show termlog` |
| 每块盘 SMART（可选增强） | `smartctl -d megaraid,<DID> -A -i -H /dev/sda` |

代码里对 storcli 的动词做了白名单校验：常规采集只允许 `show` / `get`；
写操作只有在**维护模式**下、且只允许 `start|stop locate`、`set offline`、`set missing` 四个动词，
`add / delete / create / start rebuild / download / clear` 一律拒绝。
不做重建、不清日志、不刷固件、不 reset。

## 安装包产物（对齐族谱口径，7 个包）

```
/vol1/1000/安装包/raidmon/
├── Linux/    raidmon-<ver>-fnos.fpk
│             raidmon-v<ver>-linux-amd64.tar.gz / .zip
│             安装说明.txt / FPK安装说明.txt / docker镜像源.txt
├── arm/      raidmon-<ver>-arm64-fnos.fpk
│             raidmon-v<ver>-linux-arm64.tar.gz / .zip
│             同三份说明
├── Windows/  raidmon-v<ver>-Windows.zip
└── history/  旧版本归档（同平台只保留最新）
```

程序有改动就 **7 个包全出**（fpk×2 + tar.gz×2 + zip×2 + Windows zip），fpk 只随正式版出；
脚本：`scripts/build.sh`（tar.gz/zip + 说明）、`scripts/build-fpk.sh`（fpk，`fnpack`）。

## 三端安装包

| 平台 | 产物 | 用法 |
| --- | --- | --- |
| Linux amd64 | `raidmon-v1.0.2-linux-amd64.tar.gz` | 解包后 `docker compose up -d`，或 `sudo ./raidmon -once` |
| Linux arm64 | `raidmon-v1.0.2-linux-arm64.tar.gz` | 同上（包内是 aarch64 的 raidmon + storcli64） |
| Windows amd64 | `raidmon-v1.0.2-windows-amd64.zip` | 解压后**右键以管理员身份运行** `run.cmd`，面板 `http://127.0.0.1:8899` |

- 三端共用同一套 Go 源码与只读白名单；storcli 用 Broadcom 官方对应平台版本。
- 面板地址（告警消息里附带的链接）不用手填：留空会自动用本机局域网 IP + 监听端口；
  也可以在面板「设置」里指定（比如反代域名）。
- **Windows 注意**：没有 `/sys`，SMART 增强会自动关闭（温度/介质错误仍来自 storcli）；
  在线更新由内置**更新器**接管：下载完成后自动替换 exe 并拉起新版本（约 5 秒），不用手动重开。
- 更新包按平台键分发：`linux-amd64` / `linux-arm64` / `windows-amd64`，程序按自身平台自动挑。
- 安装包目录：`/vol1/1000/安装包/raidmon/{Linux,arm,Windows}/`，同平台只保留最新版本，旧的进 `history/`。

## fnOS 原生包（.fpk）

```bash
bash scripts/build-fpk.sh          # x86 + arm 两个 fpk → /vol1/1000/安装包/raidmon/fnos/
```

- 装法：fnOS「应用中心 → 手动安装」上传 `raidmon-<版本>-fnos.fpk`；安装时填面板端口（默认 8899）。
- 包内是**原生二进制**（不是 Docker），`config/privilege` 里 `run-as: root` —— 读
  `/dev/megaraid_sas_ioctl_node` 需要 root；进程由应用中心启停，`cmd/main` 带守护循环，
  在线更新让进程退出后会 2 秒自动拉起新版本。
- 数据目录：`/var/apps/raidmon/var/data/`（`config.json`、`runtime/`、`audit.jsonl`、`update-state.json`）。
- SMART 增强需要 `smartctl`（fnOS 自带 smartmontools）；没有也能跑，只是少通电时间/重映射那几列。
- **和 Docker 版二选一**：都占 8899，装 fpk 前先 `docker compose down`（或安装时改端口）。

> **fpk 只在正式发版时打包**，版本号就是 `VERSION`（`x.y.z`）。fnpack 也只接受三段号，
> 四段测试版号会被拒绝；测试迭代走网关 `beta/` 通道（`scripts/release.sh --beta`），不出 fpk。

## 快速开始

```bash
# 采集一次并打印中文报告（含最近 20 条事件）
sudo ./raidmon -once -events 20 -storcli ./storcli64

# 输出 JSON（给别的程序用）
sudo ./raidmon -once -json -storcli ./storcli64

# 起网页面板
sudo ./raidmon -listen :8899 -storcli ./storcli64
# 浏览器打开 http://<机器IP>:8899
```

## 参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `-listen` | `:8899` | HTTP 监听地址 |
| `-storcli` | 自动查找 | storcli64 路径（同目录 → /opt/MegaRAID/storcli → PATH） |
| `-ctl` | `0` | 控制器编号（多卡时改 `/c1` 等） |
| `-cache` | `20s` | 状态缓存 + 后台刷新间隔 |
| `-smart` | `true` | 是否用 smartctl 补 SMART |
| `-smart-dev` | 自动探测 | 控制器呈现的虚拟盘，一般 `/dev/sda` |
| `-smart-interval` | `10m` | SMART 刷新间隔 |
| `-auth` | 空 | `user:pass`，开启 HTTP Basic 认证 |
| `-once` | | 采集一次打印文本报告后退出 |
| `-json` | | 输出 JSON 快照 |
| `-events N` | `0` | 文本报告附带最近 N 条事件 |

## 网页面板

- **告警条**：控制器/硬盘/电池/温度/事件里的异常汇总，分「故障/告警/正常」
- **控制器**：型号、序列号、固件、BIOS、驱动、ROC 温度、缓存、ECC
- **电池/掉电保护**：型号、状态、掉电保持时长、温度、下次学习时间
- **虚拟磁盘**：RAID 级别、状态、容量、缓存策略、一致性
- **物理硬盘**：槽位、状态、型号、序列号、温度、介质/其他错误、预测故障、
  通电小时、重映射扇区、链路速率；点任意行看完整详情（固件/WWN/CRC 错误/SMART）
- **事件日志**：可切「自上次关机 / 全部历史」，按「全部 / 警告及以上 / 错误及以上 /
  仅严重」筛选，进度类事件默认隐藏可打开；支持一键导出

### 导出（纯只读，用于留档或发厂商）

| 按钮 | 内容 |
| --- | --- |
| 导出控制器详情 | `storcli show all` 原文 |
| 导出硬盘详情 | `storcli /eall /sall show all` 原文 |
| 导出最近日志 | 自上次关机以来的事件 |
| 导出全部日志 | 完整事件日志（自清空以来，可能上万条） |
| 固件终端日志 | `show termlog`（固件崩溃/调试信息） |
| 导出诊断报告 | 上面这些内容汇总成一份中文 txt |

## 告警推送

支持 **企业微信 / 钉钉 / 飞书机器人 Webhook**、**Server酱（微信）**、**SMTP 邮件**，
可同时配多个通道。

```jsonc
{
  "panelUrl": "http://<NAS_IP>:8899",   // 消息里附带的面板地址
  "minLevel": "warn",                        // warn(默认) | crit
  "cooldownMinutes": 360,                    // 同一告警抖动抑制时间
  "onRecovery": true,                        // 恢复后推一条
  "onNewFatalEvent": true,                   // 新增 fatal 事件推一条

  // 企业微信 / 钉钉群机器人（kind: wecom | dingtalk，报文相同）
  "webhook": { "kind": "wecom", "url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx" },

  // Server酱（微信推送，key 形如 SCTxxxx）
  "serverchan": { "key": "" },

  // 邮件（465 走隐式 TLS，587/25 走 STARTTLS）
  "email": {
    "host": "smtp.qq.com", "port": 465,
    "user": "you@qq.com", "pass": "邮箱授权码",
    "from": "you@qq.com", "to": ["you@qq.com"]
  }
}
```

也可以用环境变量直配（compose 里更方便）：

| 环境变量 | 说明 |
| --- | --- |
| `RAIDMON_WEBHOOK_URL` / `RAIDMON_WEBHOOK_KIND` | 机器人地址与类型 |
| `RAIDMON_SERVERCHAN_KEY` | Server酱 key |
| `RAIDMON_SMTP_HOST/PORT/USER/PASS/FROM/TO` | 邮件参数 |
| `RAIDMON_PANEL_URL` / `RAIDMON_MIN_LEVEL` | 面板地址 / 最低推送级别 |

**推送时机**：新增告警、级别升级（warn→crit）、告警恢复、出现新的 fatal 事件；
启动时先建基线，不会把历史告警一次性刷出来；冷却期内的抖动不会重复推。

**怎么配**：面板右上角「设置」里填，保存即生效（存在 `/data/config.json`）；
「测试推送」会逐通道回显成功/失败原因。也可以直接调接口：

```bash
curl -X POST http://<NAS_IP>:8899/api/settings/test
curl -X POST http://<NAS_IP>:8899/api/settings -H 'Content-Type: application/json' -d @cfg.json
```

消息示例：

```
【RAID 故障】DRAGON · LSI MegaRAID SAS 9271-8i
时间：2026-11-29 20:38:19
阵列：0/0 RAID6 10.913 TB(正常)  硬盘：5 块  控制器温度：82°C

本次新告警：
· [错误] 硬盘 16:1：状态 离线（Offln）

当前未处理：
· [告警] 控制器：ROC 温度 82°C 偏高（正常 55–75°C），注意机箱散热

面板：http://<NAS_IP>:8899
```

## 在线更新

面板「设置」里填网关的 `latest.json` 地址即可检查/一键更新；更新包只替换
`<数据目录>/runtime/raidmon`（容器里是 `/data/runtime/raidmon`），镜像不用重建，
进程退出后由 restart 策略拉起新版本。

```jsonc
// 网关上的 /raidmon/latest.json（与 raidmon 项目同目录结构）
{
  "version": "v1.0.1",
  "notes": "更新说明",
  "releaseAt": "2026-11-29",
  "packages": {
    "linux-amd64": {
      "url": "raidmon-v1.0.1-linux-amd64.zip",   // 相对路径，按 latest.json 地址解析
      "size": 3158709,
      "sha256": "a8d79e18…"
    }
  }
}
```

接口：

| 接口 | 说明 |
| --- | --- |
| `GET /api/version` | 当前版本、平台、数据目录、运行时二进制路径 |
| `GET /api/update/check` | 拉清单比对版本（点分段数值比较），返回 `hasUpdate/latest/notes/package` |
| `POST /api/update/apply` | 重新拉清单 → 下载 → 校验 size+sha256 → 按文件头识别 zip/tar.gz → 取 `raidmon(.exe)` → 校验魔数（ELF/PE）→ 替换 → 重启 |

要点（都是实机踩过的）：

- 更新包用 **zip**：网关对 `*.tar.gz` 会强制验授权，zip 免授权；
- 校验 sha256 与 size，失败直接拒绝，不会把程序换坏；
- 旧版本 ≥ 清单版本时 `apply` 返回 400，**不会降级**；
- 容器里靠 `entry.sh` 优先执行 `/data/runtime/raidmon`，所以重启后仍是新版本；
- **Windows 不能覆盖运行中的 exe**，所以走内置更新器：主进程把新 exe 放到临时目录后，
  以 `-update-helper` 模式拉起它 → 旧进程退出 → 更新器给旧 exe 改名、落新文件、再拉起新版；
  启动时会清理残留的 `raidmon.exe.old`；
- **回退方法**：`rm /vol1/1000/Docker/raidmon/data/runtime/raidmon` 再重启容器，即回到镜像自带版本；
- 更新源推荐写网关的**反代地址**：`https://zupu-update.lijiacore.com:4440/raidmon/latest.json`
  （Lucky 反代 → 宿主 18080 → 网关容器；公网/内网/本机都能用，已实测 200 与 Range 206）；
- 同机也可以写 `http://127.0.0.1:18080/raidmon/latest.json`。注意**不要**写本机局域网 IP 的那个
  映射端口（`<NAS_IP>:18080`）：宿主机访问自己的「局域网 IP : docker 映射端口」会因回包被丢而超时
  （从别的机器/容器访问是通的）。程序内置了回环回退：填本机地址且直连失败时，会自动换 `127.0.0.1` 同端口重试。

发版（本项目脚本没做自动上传，手工两步）：

```bash
# 1) 打包成 zip（只放二进制）
cd /vol1/1000/开发/raidmon && CGO_ENABLED=0 go build -trimpath -buildvcs=false \
  -ldflags "-s -w -X main.Version=$(cat VERSION)" -o /tmp/raidmon . && (cd /tmp && zip -q raidmon-v$(cat VERSION)-linux-amd64.zip raidmon)
cp /tmp/raidmon-v$(cat VERSION)-linux-amd64.zip /vol1/1000/Docker/gateway/packages/raidmon/
# 2) 改 latest.json 的 version / url / size / sha256 四个字段一起改
```

## 健康判定规则

| 检查项 | 判定 |
| --- | --- |
| 控制器状态 ≠ Optimal | 故障 |
| ROC 温度 ≥ 80°C / ≥ 90°C | 告警 / 故障 |
| VD 降级、离线、缺失 | 故障 |
| PD 离线、缺失、未配置(故障) | 故障 |
| PD 介质错误 > 0 | 告警 |
| 预测故障计数 > 0 或 SMART 告警 | 故障 |
| 已重映射 / 待映射扇区 > 0 | 告警 |
| SATA 链路 CRC 错误 > 0 | 告警（多为线缆/背板接触） |
| 盘温 ≥ 55°C / ≥ 60°C | 告警 / 故障 |
| 电池状态非 Optimal、保持 < 24h | 告警 |
| 自上次关机以来有 fatal 事件 | 告警 |

> 事件级别是用关键字启发式判断的（storcli 文本事件没有级别字段），
> 只用于界面着色与筛选，不能当作厂商定义的严重度。

## 部署（Docker Compose，推荐）

```bash
# 1) 配置告警通道（可选，不配就只监控）
cp conf/notify.json.example /vol1/1000/Docker/raidmon/conf/notify.json
vi /vol1/1000/Docker/raidmon/conf/notify.json

# 2) 构建并启动
cd /vol1/1000/Docker/raidmon
docker compose build && docker compose up -d
```

compose 的关键点是让容器能摸到阵列卡，并给一个可写数据卷（配置 + 在线更新下来的二进制）：

```yaml
volumes:
  - ./data:/data          # config.json、更新缓存、/data/runtime/raidmon
devices:
  - /dev/megaraid_sas_ioctl_node:/dev/megaraid_sas_ioctl_node  # 阵列卡控制通道
  - /dev/sda:/dev/sda                                          # 控制器虚拟盘，smartctl 直通
cap_add:
  - SYS_ADMIN   # megaraid_sas 驱动在 open() 里检查 CAP_SYS_ADMIN，缺了会 EACCES
  - SYS_RAWIO   # SG_IO
```

> 踩过的坑（都实测过）：
> 1. 只加 `SYS_RAWIO` 或只加 `--device` 都会报 `Controller 0 not found` —— 内核驱动
>    `megaraid_sas_ioctl_open()` 要求 `CAP_SYS_ADMIN`，缺了直接 EACCES；不需要 `privileged: true`。
> 2. 用 `ports: 8899:8899`（docker-proxy/NAT）在本机会出现「本机 127.0.0.1 能访问、局域网 IP 访问超时」，
>    所以 compose 里改用 `network_mode: host`，容器直接绑宿主 `:8899`。
> 3. 容器依赖 `/dev/megaraid_sas_ioctl_node` 与 `/dev/sda`，这两个设备节点在内核加载驱动时就已存在；
>    若哪天换卡/换盘导致设备名变化，改 compose 里的 `devices` 后 `docker compose up -d`。

### 不用 Docker 的裸机方式（可选）

```bash
sudo bash scripts/install.sh     # 装到 /vol1/1000/Docker/raidmon + systemd 服务
```

两种方式二选一，别同时开（都占 8899）。

## 版本号规则（铁律，来自 skills/version-and-release）

| 类型 | 格式 | 例子 | 约束 |
| --- | --- | --- | --- |
| 正式版 | `x.y.z` | `1.0.1` | **未经明确要求只递增第三段**（1.0.0 → 1.0.1） |
| 测试版 | `x.y.z.mmdd.n` | `1.0.1.1129.1` | 前三位必须是当前正式版号，`mmdd` 是出包当天 |

- 版本号唯一来源是项目根 **`VERSION`** 文件，`scripts/build.sh`、Docker 构建参数、离线包名都从它读；
- 「升第二段（minor）」必须用户明确说，功能再多也只能 1.0.1 → 1.0.2；
- 发测试版只走网关 `beta/`，不写更新日志、不推代码；
- 正式版发完：`changelog.md` 顶部加一条（最新在最上面），网关 `latest.json` 的
  `version/url/size/sha256/releaseAt` 五个字段一起改。

## 打包与发版

```bash
bash scripts/build.sh                       # 三端离线包 → /vol1/1000/安装包/raidmon/{Linux,arm,Windows}/
bash scripts/release.sh                     # 发正式版：三端更新包 + latest.json + 公网校验
bash scripts/release.sh --beta 1.0.8.1130.1 # 发测试版：只写网关 beta/，不动正式版
bash scripts/release.sh --clean-beta        # 正式版发完清空测试版通道
```

**测试性改动一律走 `--beta`**（版本号 `x.y.z.mmdd.n`，前三段 = 当前正式版）；正式版只在明确要求时发，
且只递增第三段。脚本会校验测试版前缀并拒绝不合规的版本号。

包内结构（解包 `docker compose build && docker compose up -d` 即可，无需源码和 Go）：

```
raidmon-v1.0.1/
├── raidmon                 # 已编译二进制
├── bin/storcli64
├── Dockerfile              # 运行镜像（不再编译）
├── docker-compose.yml      # context: .
├── conf/notify.json.example
├── README.md
├── raidmon.service         # 裸机 systemd 方式
└── install.sh
```
storcli64 不提交进 git（体积 + 闭源授权），由 `scripts/fetch-storcli.sh` 按
sha256 下载官方包并解出（地址与校验值固化在脚本里）。

## 目录

```
main.go        启动、参数、HTTP 路由、只读白名单
settings.go    设置页 API（告警/更新源）与更新接口
config.go      data/config.json 读写、脱敏、校验
update.go      latest.json 检查 + 下载校验 + 替换重启
translate.go   事件日志英文 → 中文规则表
storcli.go     storcli 调用与 JSON 解析（控制器/VD/PD/电池/机框）
events.go      事件日志文本解析 + 级别启发式
smart.go       smartctl 直通采集 SMART
helper.go      Windows 更新器（等旧进程退出 → 替换 exe → 拉起新版本）
notify.go      告警推送（webhook / Server酱 / SMTP）+ 抖动抑制
notify_test.go 推送状态机与事件解析的单元测试
snapshot.go    快照结构、健康判定、中文文本报告
web/index.html 内嵌网页面板（无外部依赖）
Dockerfile     多阶段构建（alpine + smartmontools）
docker-compose.yml  容器部署（devices + caps 见上）
conf/          notify.json 示例
entry.sh       容器入口：优先跑 /data/runtime/raidmon（在线更新下来的）
deploy/        systemd unit（裸机方式用）
scripts/       build.sh 三端离线包 / release.sh 发版 / install.sh / fetch-storcli.sh
bin/           storcli 三平台（linux-amd64、linux-arm64、windows-amd64）
```

## 截图

| 面板 | 单盘详情（含 SMART） | 设置 / 在线更新 |
| --- | --- | --- |
| ![](docs/panel.png) | ![](docs/detail.png) | ![](docs/settings.png) |

## 已验证环境

- LSI MegaRAID SAS 9271-8i（SAS2208，固件 3.450.75-4319，驱动 megaraid_sas 07.734）
- 5 × WDC WD40EJRX 4TB SATA，RAID6 一个 10.9TB VD
- iBBU-09 电池，Debian 12 / fnOS，内核 6.18

## 开发

```bash
go build -o raidmon .          # 需要 Go 1.21+
go test ./...
bash scripts/build.sh          # 三端离线包
bash scripts/build-fpk.sh      # fnOS 原生包（需要 fnpack）
```

目录约定见 `deploy/`（systemd unit）与 `docker-compose.yml`。
