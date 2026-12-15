# gammu-smsd-go

基于 **Golang + CGo (`libgammu`)** 实现的 Linux 多串口（TTY）短信接收守护服务：
- 支持配置单个或多个 TTY 串口并发监听（每个串口独立 `GSM_StateMachine` 与 OS 线程绑定）。
- **[关闭 WWAN，保留串口收发短信](#关闭-wwan保留串口收发短信可选)**：按模组设置 `devices[].disable_wwan: true`，禁用对应的 Linux USB 网卡。默认关闭此功能。
- **启动容错 & 运行期断线自愈**：
  - 启动时部分或全部 TTY 未就绪/连接失败**不会导致服务崩溃或阻塞正常端口**；超观察窗口后汇总日志并推送 Telegram 告警，后台按指数退避持续探测重连。
  - 运行期间通过**设备节点 `(Dev, Ino)` 漂移检测** + **`libgammu` 错误分级判定**，实时捕获 USB 拔插、掉线重枚举、AT 假死等故障，立即释放失效句柄与串口锁、将 Gammu `phones` 表置为离线，并在硬件恢复后自动重连、排空离线期间滞留在 SIM 卡的短信。
- **长短信（UDH）驻卡等待拼接**：分片未收齐前暂不删卡，收齐或超过 `multipart_timeout` 后完整拼合入库并一次性清理所有槽位。
- **100% 兼容原版 Gammu MySQL 表结构 & 自动重连自愈**：复用 `gammu` / `inbox` / `phones` / `sentitems` 表，不破坏老库字段；内置连接池活性保活（自动注入拨号/读写超时、`CheckConnLiveness`、`conn_max_idle_time`）、遇坏连接/服务端重启时自动清空失效空闲池并透明重试事务；即便启动或运行期间 MySQL 长时间不可用也不会崩溃，新短信会安全保留在 SIM 卡内不删除，并通过 Telegram 直连发送数据库断连/恢复告警，待 MySQL 恢复后自动补建表、重载别名并补入库推送。
- **AT 识别与发信复核**：连接或重连时通过 `AT+ICCID` / `AT+QCCID` / `AT+CCID` / `AT^ICCID?` / `AT+CRSM=176,12258,0,0,10` 读取 ICCID，通过 `AT+CNUM` / `AT+CPBS="ON"` + `AT+CPBR=1,5` 或 `libgammu` `MEM_ON` 读取本机号。可用 `devices[].iccid_at_cmd` / `number_at_cmd` 自定义查询指令。同一串口的工作线程在调用 libgammu 发信前通过保留的 AT 句柄复核目标 ICCID（仅有号码时复核号码）；已知身份无法核实或不匹配时中止发信。
- **动态 SIM 身份绑定与防 TTY 漂移**：将物理 TTY 串口池（`devices:`）与逻辑 SIM 档案/别名（`sims:` 及运行时 `/alias` 命令）解耦；即使重启或 USB Hub 重置导致 `/dev/ttyUSB0` 与 `/dev/ttyUSB2` 顺序互换，收到短信写入 Gammu `inbox.RecipientID`、推送 Telegram 以及通过 `/send <别名/号码/ICCID/尾号>` 发信都能自动跟随真实的 SIM 卡而非死板绑定端口，并在发信执行前二次校验 `ICCID` 防止串卡。
- **Telegram Bot 交互命令**：服务启动时自动通过 `setMyCommands` 注册命令菜单，支持长轮询接收 `/status`、`/devices`、`/send <卡别名/号码/ICCID/尾号> <收件人> <内容>`、`/alias <卡标识> <新别名> [备注]` 及 `/help`。
- **本地命令行管理工具（CLI）与交互式配置向导**：提供 `gammu-smsd-go wizard`（自动扫描本机 TTY、探测 SIM 卡 `ICCID`/本机号/`IMEI`、去重同模组双 AT 口、引导配置别名/MySQL/Telegram 并测试连通性）与 `gammu-smsd-go scan` 只读探测命令；守护进程同时监听本地 Unix Domain Socket（`/run/gammu-smsd-go/gammu-smsd-go.sock`，不暴露任何网络端口），支持 `status`、`devices`、`send`、`alias`（均支持 `-json` 输出）。

---

## 一、Linux 依赖安装与编译

### Debian / Ubuntu
```bash
sudo apt update
sudo apt install -y build-essential pkg-config libgammu-dev
```

### RHEL / Rocky / AlmaLinux / Fedora
```bash
sudo dnf install -y gcc pkgconf-pkg-config gammu-devel
```

### 编译与测试
```bash
# 运行单元测试（跨平台支持）
make test

# Linux + libgammu 下自动运行隔离的伪串口测试。MariaDB 集成测试需指定一次性空库：
GAMMU_TEST_DSN='root@tcp(127.0.0.1:3306)/gammu_test' go test -count=1 -run '^TestMySQLIntegration$' ./internal/store

# 在 Linux 上使用 CGo 链接 libgammu 编译
make build
# 产出二进制：./bin/gammu-smsd-go
```

也可以在 macOS/任意宿主机通过 Docker 构建真正的 Linux CGo 镜像或 `amd64`/`arm64` Debian 安装包：
```bash
make docker-build

# 构建 x86_64 (amd64) 与 aarch64 (arm64) Debian .deb 安装包（同时兼容 Debian 13 libgammu8t64 与 Debian 12 libgammu8）
make package-deb-amd64
make package-deb-arm64
# 目标主机安装：
sudo apt update && sudo apt install -y ./gammu-smsd-go_*_<amd64|arm64>.deb
```

仓库内置了 GitHub Actions 工作流（`.github/workflows/release-deb.yml`），每次推送至默认分支或 `v*` 标签时会自动编译并发布 `amd64`（`x86_64`）与 `arm64`（`aarch64`）的 `.deb` 包及 `SHA256SUMS` 到 GitHub Releases。

---

## 二、配置文件与 Gammu MySQL 兼容性

复制配置模板（`config.yaml` 已被 `.gitignore` 忽略，切勿将真实密码与 Token 提交到仓库）：
```bash
cp config.example.yaml config.yaml
```

### 兼容原版 Gammu MySQL 的关键选项
- **升级现有部署**：默认自动迁移会补建 `sms_part_receipts`、`telegram_notify_parts`、`telegram_notify_delivery`、`telegram_dnd_settings` 和 `telegram_dnd_hold`。设置 `mysql.auto_migrate: false` 时，请先在目标库执行新版 [`deploy/sql/gammu_mysql.sql`](deploy/sql/gammu_mysql.sql)，再启动新版服务。即使未启用免打扰，Telegram 队列也需要这两张 DND 表。向导的 MySQL 连通性测试只执行 Ping，不会建表。服务自动开启 DSN 的 `parseTime=true`。
- `delete_after_store: false` 时保留卡内短信。每个分片的槽位、原始时间、正文和 UDH 等信息参与生成指纹，与入库事务一起记录。重复轮询、重启和部分删卡失败时会跳过已入库分片，删除成功或发现槽位已清空后释放记录。
- Telegram 按队列任务和 Chat ID 保存已确认的分段进度。一个会话失败不会阻止投递到其他会话；重试从尚未确认的段继续。若 Telegram 已接收但响应丢失，或本地进度写入失败，仍可能重复投递。
- 建表 SQL 位于 [`deploy/sql/gammu_mysql.sql`](deploy/sql/gammu_mysql.sql)。开启 `mysql.auto_migrate: true` 时程序会自动幂等创建缺失的表，**绝不会对已有的 `gammu`、`inbox`、`phones` 表执行 `ALTER TABLE`**。
- `mysql.inbox_storage_mode`：
  - `merged`（默认推荐）：长短信拼合完成后在 `inbox` 写入 **1 条完整记录**（`TextDecoded` 为完整正文，`Text` 按 Gammu 规范写入大端 UCS-2BE 十六进制串，`RecipientID` 写入对应设备的 `phone_id`）。
  - `raw_parts`（严格兼容 Kalkun / PlaySMS 等原版前端）：按原始 PDU 分片带 `UDH` Hex 逐行写入 `inbox`，推送到 Telegram 的仍然是完整拼接后的一条消息。
- `mysql.mark_inbox_processed_on_push`：默认 `false`。开启后，全部目标推送成功时在同一事务中标记队列和该短信关联的所有 `inbox` 分片。旧版本已入队的任务仅有首条记录 ID。

---

## 三、推荐：固定 Linux 多串口 TTY 路径（防重启/拔插编号漂移）

当多口 USB 猫池或 4G 模组运行期间发生 USB 掉线重枚举，`/dev/ttyUSB0` 可能变成 `/dev/ttyUSB1`。强烈建议按以下方式固定端口路径：

1. **使用 udev 生成的持久化软链**：
   ```bash
   ls -l /dev/serial/by-id/
   ls -l /dev/serial/by-path/
   ```
   多台同型号设备没有独立序列号时，建议用 **`by-path`** 固定 USB 物理插口。更换插口或调整 Hub 层级后，路径可能改变。设备有唯一序列号且需要换插口时，可用 `by-id`。

   运行 `gammu-smsd-go scan` 查看 TTY 与 `by-path` 的对应关系（`-json` 输出字段为 `by_path`）。在 `wizard` 中按编号选好串口后，输入 `by-path`；没有该软链的端口保留原配置，新端口使用 TTY 路径。也可直接将扫描得到的完整路径写入 `config.yaml`：
   ```yaml
   devices:
     - port: "/dev/serial/by-path/pci-0000:00:14.0-usb-0:2:1.2-port0"
   ```
   服务每次轮询前都会检查软链目标的 `(Dev, Ino)`，发现设备重枚举后自动重连。

2. **或编写 `udev` 规则**（`/etc/udev/rules.d/99-gsm-modems.rules`）：
   ```udev
   SUBSYSTEM=="tty", ATTRS{idVendor}=="2c7c", ATTRS{idProduct}=="0125", ENV{ID_USB_INTERFACE_NUM}=="02", SYMLINK+="ttyGSM_SIM1", GROUP="dialout", MODE="0660"
   ```
   重载规则：`sudo udevadm control --reload-rules && sudo udevadm trigger`

### 关闭 WWAN，保留串口收发短信（可选）

在目标 `devices` 条目中设置 `disable_wwan: true`（默认 `false`）。这会断开该 USB 模组在 Linux 上的数据网络，保留所有串口，不关闭蜂窝射频，也不修改模组固件配置。

```yaml
devices:
  - port: "/dev/ttyUSB2"
    disable_wwan: true
```

服务在串口连接、重连及每次心跳时，根据 TTY（含软链接）定位同一 USB 设备，对支持的网络接口写入 `authorized=0`。若同一模组配置了多个串口，任一串口开启即可。权限不足或发现不支持的网卡时记录警告，继续收发短信。

| 网络类型 | 支持的 Linux 驱动 |
| --- | --- |
| QMI 及厂商驱动 | `qmi_wwan`、`qmi_wwan_q`、`GobiNet`、`sierra_net` |
| MBIM / NCM | `cdc_mbim`、`cdc_ncm`、`huawei_cdc_ncm` |
| ECM / RNDIS | `cdc_ether`、`rndis_host` |

**默认 systemd 用户需授权**：用 `lsusb` 查看模组的厂商和产品 ID，用 `lsusb -t` 核对驱动。将以下规则保存为 `/etc/udev/rules.d/90-gammu-wwan.rules`，把示例 `2c7c`、`0125` 换成实际值。这条规则只授予 `gammu-smsd` 写入匹配网络接口的权限。

```udev
ACTION=="bind", SUBSYSTEM=="usb", ENV{DEVTYPE}=="usb_interface", ATTRS{idVendor}=="2c7c", ATTRS{idProduct}=="0125", DRIVER=="qmi_wwan|qmi_wwan_q|GobiNet|sierra_net|cdc_mbim|cdc_ncm|huawei_cdc_ncm|cdc_ether|rndis_host", RUN+="/bin/chown gammu-smsd /sys%p/authorized"
```

执行 `sudo udevadm control --reload-rules`，重新插拔模组后执行 `sudo systemctl restart gammu-smsd-go`。用 `ip link` 确认网卡消失，运行 `gammu-smsd-go devices` 检查串口在线状态。

**恢复 WWAN**：将该模组所有串口的 `disable_wwan` 改为 `false`，重启服务后重新插拔模组。仅关闭配置或停止服务不会重新授权已禁用的接口。

### 更换 USB 插口后在线重新扫描

USB Hub 重置、模组换插口或串口编号变化后，在服务运行时执行：

```bash
gammu-smsd-go rescan
```

也可在 Telegram 发送 `/rescan`。守护进程实时读卡，按 ICCID 匹配 USB 接口，**自动保存配置并重连，无需重启**。用 `gammu-smsd-go devices` 或 `/devices` 查看连接状态。

`rescan` 更新服务启动时 `-config` 指定的文件（通常为 `/etc/gammu-smsd-go/config.yaml`）中的 `devices[].port` 和已有 ICCID 档案的 `sims[].last_port`。即使串口没变，也会补齐缺失的 `last_port`。仅在有变更时备份原文件到同目录的 `config.yaml.bak.<时间戳>` 并原子替换。若保存失败或磁盘上的设备、SIM 配置已被手动修改，服务会取消本次切换。只查看探测结果请用 `gammu-smsd-go scan`。

- **`last_port` 可选**：优先使用 `sims[].last_port` 与 `devices[].port` 的对应关系。未填写时，可通过相同的 `devices[].phone_id` 和 `sims[].id` 关联，或沿用串口上次实际读到的 ICCID。
- **旧配置的原串口已离线**：即使服务启动后从未连上原串口，扫描也会把新接口读到的 ICCID 与 `sims[].iccid` 和已加载的 MySQL 别名记录匹配。已关联的卡优先，剩下的已知卡自动分配给参数相同的空闲设备。若设备参数不同或候选卡多于空闲设备，请为需要指定的卡补充 `last_port`，值填配置中的原路径，重启服务加载配置后再扫描。
- **选择接口**：仅按完整 ICCID 匹配，兼容第 20 位 `F` 填充。多个 AT 口读到同一卡时，优先保留原端口，其次选择唯一符合原 USB 接口号的端口。仍有歧义或未读到匹配卡时保留原路径。若最终两个设备指向同一节点，或扫描中目标节点已变化，则取消整次切换。
- **脚本调用**：`gammu-smsd-go rescan -json` 或通过本地控制 socket 调用 `POST /v1/rescan`。`old_port` 和 `port` 分别为切换前后的路径，`saved: true` 表示该项已写入配置，跳过时附带 `skipped` 原因。旧命令 `usb rescan` 和接口 `/v1/usb/rescan` 仍可使用，也会自动保存。

### 手动选择串口软链接（可选）

```bash
sudo gammu-smsd-go rebind -config /etc/gammu-smsd-go/config.yaml
# 也可以指定所有匹配设备的目标格式
sudo gammu-smsd-go rebind -format by-path  # 或 -format by-id
```

`rebind`（等价于 `wizard -only rebind`，向导选项 6）在扫描前提示选择重绑定方式。输入 **`2` 或 `by-path`** 按 USB 物理插口绑定，输入 `3` 或 `by-id` 按设备序列号绑定。直接回车选择 `keep`，沿用每个设备原有的软链接格式，普通 TTY 优先转为 `by-path`，其次为 `by-id`。指定 `-format` 可跳过此提示。

扫描时优先按完整 ICCID 查找 SIM，缺少 ICCID 时按本机号码匹配。双方 ICCID 不一致时不会仅凭号码重绑。

向导将 SIM 上次对应的 `devices[].port` 记在 `sims[].last_port`，供 `rebind` 和 `rescan` 使用。旧配置缺少该记录且有多张卡或多个串口时，请按提示选择每张卡原来的设备编号。原设备的轮询参数、标签等随该卡保留。

- **在线串口**：`rebind` 通过本地控制接口让守护进程在串口工作线程中实时读取 SIM。读卡失败或旧版服务缺少该接口时，跳过该串口，不使用缓存。升级后请先重启服务再重绑。
- **空闲串口**：`scan -config …`、`wizard` 和 `rebind` 优先使用对应设备的波特率及自定义 AT 指令。新端口先尝试 `at115200`，找不到身份时再尝试配置中的其他组合。可用 `-connection at9600` 等显式覆盖探测波特率。
- **多个 AT 口**：仅考虑有目标格式软链接的候选口。优先保留原端口，其次匹配原 USB 接口号；仍有多个候选时，按提示选择编号，回车或输入 `0` 跳过。

核对新旧路径后确认。写入前向导再次检查设备节点和软链接目标的 `(Dev, Ino)`，如发生变化、断开或端口冲突则中止，请重新扫描。检查通过后会备份原配置并写入新绑定。运行中的服务需执行 `sudo systemctl restart gammu-smsd-go` 加载新配置。

---

## 四、Linux `systemd` 部署

```bash
# 创建专用运行用户并加入串口访问组（Debian/Ubuntu 为 dialout，RHEL 为 uucp）
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin gammu-smsd
sudo usermod -aG dialout gammu-smsd

# 安装二进制、配置模板与 systemd 单元
sudo make install

# 编辑真实配置（数据库 DSN、TTY 路径、Telegram Bot Token & Chat ID）
sudo vim /etc/gammu-smsd-go/config.yaml

# 启动并设置开机自启
sudo systemctl enable --now gammu-smsd-go

# 查看实时日志
sudo journalctl -u gammu-smsd-go -f
```

**从旧版本升级**：更新 `.deb` 或重新运行 `sudo make install`，同时更新 systemd 单元与目录权限。手动安装后执行 `sudo systemctl restart gammu-smsd-go`。服务账号 `gammu-smsd` 需要对配置所在目录有写权限，才能创建备份和原子替换文件。使用自定义目录时，请同步调整 systemd 的 `ReadWritePaths`；容器部署时需挂载可写的配置目录。

---

## 五、Telegram Bot 交互命令

当 `telegram.enabled: true` 且 `telegram.commands_enabled: true`（默认开启）时，服务启动后会自动向 Telegram 注册菜单命令并通过 `getUpdates` 长轮询接收调用（无需公网 IP 或 Webhook，自动复用 `telegram.proxy_url` 代理）。

| 命令 | 说明 | 示例 |
| --- | --- | --- |
| `/status` | 查看服务版本、运行时长、MySQL 入库模式、推送队列统计，以及每个 TTY 串口当前 SIM 卡的别名、本机号、ICCID、IMEI、信号与异常原因 | `/status` |
| `/devices` | 查看当前所有 SIM 卡的快捷别名、本机号、ICCID 与实际挂载的物理串口 | `/devices` |
| `/rescan` | 按 ICCID 匹配 USB 串口，自动保存配置并切换接口 | `/rescan` |
| `/send <卡标识> <号码> <内容>` | 支持按 **SIM 别名 / SIM ID / 本机号 / ICCID / 唯一尾号(>=4位) / 当前端口** 动态定位目标卡所在 TTY 发送短信（支持中文长短信与多行正文，发信前二次校验 ICCID 防串卡），并归档至 Gammu `sentitems` 表 | `/send yd1 +8613800138000 您好，测试短信` |
| `/alias <卡标识/端口> <新别名> [备注]` | 为指定 SIM 卡动态绑定或修改快捷别名（持久化到 MySQL `telegram_sim_aliases` 表，重启及 TTY 顺序变化后依然生效） | `/alias /dev/ttyUSB0 yd1 移动主卡` |
| `/setcommand` | 通过 `setMyCommands` 重新注册机器人的默认命令菜单，无需重启服务。也支持 `/setcommands` | `/setcommand` |
| `/dnd` | 查看免打扰时段、策略、预计恢复时间和待补推数量，或在线修改设置 | `/dnd help` |
| `/help` | 查看所有命令说明与发信示例 | `/help` |

### 过滤串口短暂断线和恢复

在 `config.yaml` 的 `telegram` 下设置 `device_alert_debounce`，重启服务后生效：

```yaml
telegram:
  notify_device_events: true
  device_alert_debounce: 10s
  device_alert_cooldown: 1m
```

- 每个串口独立计时。检测到断线后，若 10 秒内重新连上，断线和恢复都不通知，也不进入免打扰汇总。持续离线 10 秒才通知；之后连续在线 10 秒才通知恢复。
- 启动检查发现异常时也会等待 10 秒，只汇总仍未成功连接过的串口。实时状态、重连和收信照常运行。
- `device_alert_debounce` 默认 `0s`，即不等待。`device_alert_cooldown` 限制同一串口两次断线告警的最短间隔；开启防抖后，若冷却结束时仍持续离线且已达到防抖时长，会补发该断线告警。

### 免打扰与汇总补推

默认关闭。要在每天 **23:00 至次日 08:00** 暂停短信和系统通知、早上统一汇总，使用默认配置时直接向 Bot 发送 `/dnd on`。也可以在 `config.yaml` 现有的 `telegram` 节点下加入 `dnd`，然后重启服务：

```yaml
telegram:
  dnd:
    enabled: true
    timezone: "Asia/Shanghai"
    periods:
      - start: "23:00"
        end: "08:00"
    sms: "digest"
    system: "digest"
```

每天按指定时区执行，包含开始时刻，不含结束时刻。可添加多个时段；相邻或重叠时段连续生效，最后一个时段结束才补推。开始和结束不能相同，合并后不能覆盖全天。

| `sms` / `system` 策略 | 时段内 | 时段结束 |
| --- | --- | --- |
| `digest`（默认） | 暂停推送 | 按 SIM 卡分组、按时间整理短信，合并重复系统告警 |
| `silent` | 立即发送，通知不响铃 | 不重复发送 |
| `defer` | 暂停推送 | 逐条补发原消息 |
| `normal` | 正常推送 | 不重复发送 |
| `ignore` | 不推送 | 不补发，原短信保留在 `inbox` |

例如，想让短信立即静音送达、系统告警留到早上汇总，发送 `/dnd sms silent` 和 `/dnd system digest`。`system` 适用于已开启的串口及 MySQL 告警。免打扰不影响收信、入库、SIM 卡清理或 Bot 命令回复。

| Telegram 命令 | 效果 |
| --- | --- |
| `/dnd`、`/dnd help` | 查看状态及编号、查看用法 |
| `/dnd on`、`/dnd off` | 启用定时，或关闭定时和临时免打扰并补推 |
| `/dnd add 12:00 13:30`、`/dnd del 1` | 添加时段或按编号删除；添加后若未启用，发送 `/dnd on` |
| `/dnd timezone Asia/Shanghai` | 设置时区 |
| `/dnd sms digest`、`/dnd system defer` | 分别设置短信和系统通知策略 |
| `/dnd now 2h` | 从现在起临时启用，也可用 `30m`，最长 30 天；与定时时段重叠时连续生效 |
| `/dnd flush` | 立即请求补推积压，保留免打扰设置 |
| `/dnd reset` | 清除 Telegram 覆盖及临时设置，恢复服务启动时加载的 YAML 配置 |

设置由所有推送会话共用。Telegram 修改保存到 MySQL 后立即生效，重启仍优先于 YAML；仅使用 `now` 不会固定 YAML 中的定时配置。修改 YAML 后需重启服务，若 `/dnd` 显示配置来源为 Telegram，再用 `/dnd reset` 切回。

短信和串口告警在 MySQL 队列中等待，等待期间不计失败重试。每批最多整理 100 条，长汇总自动分段，重启后按会话继续投递。MySQL 断连和恢复告警单独发送，等待补推时暂存在内存中，服务重启会丢失这部分告警。

### 权限与安全保护
- **Chat 白名单**：仅响应来自 `telegram.chat_ids` 中配置的私聊或群组命令，其他陌生会话的命令会被静默忽略并记录 `WARN` 日志。
- **可选 User ID 二次白名单**：群组场景下可在 `telegram.allowed_user_ids` 中限定仅允许特定管理员用户调用命令。
- **目标机器人校验**：带 `@用户名` 的命令仅在用户名与 `getMe` 返回的机器人一致时执行（忽略大小写，缓存 5 分钟）。查询失败时忽略带目标的命令。
- **重启防误发保护**：对于发送时间早于本次服务启动前 2 分钟的历史 `/send` 指令会自动拦截提示，防止服务重启后误发旧指令。

---

## 六、命令行管理工具（CLI）

`gammu-smsd-go` 在以 Linux `systemd` 服务运行时，会自动创建本地控制 Unix Domain Socket（默认 `/run/gammu-smsd-go/gammu-smsd-go.sock`，非 root 前台调试回退至 `/tmp/gammu-smsd-go.sock`），支持在同一台主机上通过命令行直接与运行中的守护进程安全交互（不争抢串口句柄）：

```bash
# 0. 交互式配置向导（推荐首次部署或新增 SIM 卡时运行）
sudo gammu-smsd-go wizard                # 等价别名: init / setup / configure
sudo gammu-smsd-go wizard -only sims     # 仅扫描串口并增改 SIM 卡 ICCID / 手机号 / 别名（保留现有 MySQL/Telegram 配置）
sudo gammu-smsd-go scan                  # 只读扫描本机 TTY 串口与 SIM 卡 ICCID / IMEI（支持 -json）

# 1. 查看服务整体状态（版本、运行时长、MySQL 健康度、Telegram 队列、全部串口状态）
gammu-smsd-go status
gammu-smsd-go status -json

# 2. 列出当前 TTY 物理端口与 SIM 卡（别名、SIM ID、本机号、ICCID、运营商、信号、IMEI）的实时映射关系
gammu-smsd-go devices          # 等价别名: ttys / sims / list
gammu-smsd-go devices -json
gammu-smsd-go rescan           # 按 ICCID 自动匹配 USB 串口并保存配置，支持 -json

# 3. 使用指定 SIM 卡发送短信（支持按别名 / SIM ID / 本机号 / ICCID / 唯一尾号 / 端口动态路由）
gammu-smsd-go send yd1 +8613800138000 "服务器巡检正常"
gammu-smsd-go send -from yd1 -to 10086 -text "CXLL" -json

# 也支持从标准输入读取多行短信内容（适合监控告警脚本调用）
printf "告警主机: node-01\n磁盘使用率: 95%%\n" | gammu-smsd-go send yd1 13800138000 -

# 4. 为 SIM 卡绑定持久化快捷发信别名（重启或 TTY 漂移后依然生效）
gammu-smsd-go alias /dev/ttyUSB0 yd1 移动主卡
```

### 非 root 用户免 sudo 使用 CLI
`systemd` 服务默认以 `0660` 权限创建 `/run/gammu-smsd-go/gammu-smsd-go.sock`（属组 `gammu-smsd`）。将日常运维账号加入 `gammu-smsd` 组后重新登录，即可无需 `sudo` 直接执行所有 CLI 命令：
```bash
sudo usermod -aG gammu-smsd <你的用户名>
```

---

## 七、常见问题排查

- **取消操作**：向导中 5 秒内连续按两次 Ctrl+C 可中止输入或串口探测。发送请求在排队时取消会跳过发送；如果已提交给模组后超时，请先确认发送结果再决定是否重试。
- **启动提示部分 TTY 未就绪**：请检查 `sudo ls -l /dev/ttyUSB*` 权限及用户是否在 `dialout` 组；确认没有同时运行原版 `gammu-smsd` 或 `ModemManager` 占用同一串口（建议停用 `ModemManager`：`sudo systemctl disable --now ModemManager`）。
- **启用 `disable_wwan` 后网卡仍存在**：先用 `gammu-smsd-go devices` 确认目标串口在线，再运行 `sudo journalctl -u gammu-smsd-go -b -g 'WWAN|disable_wwan'`。若提示 `permission denied`，请核对 [udev 规则](#关闭-wwan保留串口收发短信可选)中的厂商和产品 ID，重载规则后重新插拔模组。若提示 `unsupported network driver`，该驱动会被跳过。成功时日志显示 `disabled USB WWAN interfaces` 和接口编号。
- **开启底层 AT 指令日志**：将 `log.level: "debug"` 且 `log.gammu_debug: true` 即可实时输出 `libgammu` 与模组的完整 AT 交互日志。
- **Telegram 推送受限或超时**：在 `telegram.proxy_url` 中配置 `http://127.0.0.1:7890` 或 `socks5://127.0.0.1:1080`；网络中断期间所有短信已安全保存在 MySQL `inbox` 与 `telegram_notify_queue`，恢复后自动续推。
