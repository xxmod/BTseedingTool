# BTSeeder

轻量级 Go 自动做种控制面，以 **Transmission** 为底层 BitTorrent 引擎基座，面向远端 Linux VPS 部署，内置纯色极简 Web 管理端并配套 Windows 多服务器桌面管理端。

## 核心特性

- **Transmission 引擎基座（托管 + 外接双模式）**：
  - **托管模式（默认）**：自动拉起并守护本机 `transmission-daemon`，生成独立 `127.0.0.1` 鉴权 `settings.json` 与随机强密码，免手动配置，具备原生 Transmission 客户端指纹（PT 站白名单友好）、极低内存占用与高并发上传性能。
  - **外接模式**：支持通过 `--tr-mode external` 或设置页直接连接已有的 Transmission JSON-RPC 服务（兼容 Transmission 3.x / 4.x）。
  - 服务端完全移除纯 Go BT 协议栈依赖，二进制体积大幅缩减。
- **多格式 BT / PT 订阅源自动拉取**：内置开源合规公共源（LinuxTracker、DistroWatch、Arch Linux、Internet Archive），全面兼容 **RSS 2.0、Atom、Torznab（Jackett/Prowlarr）、NexusPHP（PT 站）、Nyaa、Internet Archive（集合 RSS / AdvancedSearch JSON / 详情页）、`torrent:`/`bt:` 扩展标签、JSON API、HTML 目录/列表页与纯文本列表**，自动转码 **GBK / GB18030 / Big5**，并支持为单个订阅源配置可选 `Cookie` / `User-Agent`；手动添加支持 v1/v2（BEP 52）磁力链接、纯 40 位 Hex / 32 位 Base32 / 64 位 v2 InfoHash、`archive.org/details/<id>`、`.torrent` URL 及文件上传。
- **按“高下载者 / 低做种者”自动优先选种**：自动提取 Nyaa、Torznab（支持由 `peers - seeders` 推算）、JSON API 及正文中的做种者/下载者数，跨源汇总后优先挑选下载者多、做种者少（且排除 0 做种死种）的高上传潜力新种，并支持配置最少做种者、最少下载者与最多做种者门槛。
- **Tracker 列表订阅与双层 PT 安全防线**：内置主流 GitHub Tracker 列表（含 `XIU2/TrackersListCollection` Best/All/HTTP 与 `ngosang/trackerslist` 及官方 CDN 镜像回退）、支持自定义订阅 URL 与高优先级手动 Tracker（自动兼容 Transmission 4.x `trackerList` 与 3.x `trackerAdd`）；自动识别 `private=1` 私有种子及**带有 PT 标识的订阅源**并严格禁止注入公共 Tracker；支持一键开启 **全局 PT 安全模式**（通过 RPC 动态关闭 Transmission 的 DHT / PEX / LPD 并禁止全部公共 Tracker 同步与注入）。
- **硬盘配额与保种保护淘汰**：支持配置本地空间上限（如 40GB），默认采用**带保护门槛的滚动淘汰**（仅淘汰满足最低保种时长且达到目标分享率或长期无上传死种超时的已完成任务；全在保护期内绝不强删），也可随时切换为**只存不删**模式；支持种子列表多选与批量删除。
- **月流量熔断限制**：独立配置月上传上限、月下载上限、月双向总流量上限与每月重置日（1–28 号）；基于 Transmission `uploadedEver`/`downloadedEver` 增量计费（接入已有 Transmission 种子自动建立基线，不误计历史流量），超标立即停止全部任务，到期自动清零并恢复做种。
- **实时 Peer 观测与限速**：实时查看全局上传/下载速度、累计流量、最近 3 分钟纯色速率折线图、当前对接用户总数及 Transmission 原生 Peer 明细（地址、客户端、uTP/TCP、加密标识、实时上传/下载速率、状态标志、入站/出站、对方进度）；支持通过 RPC 热更新全局上传/下载限速。
- **单密码安全登录 & HTTPS 100 年自签证书**：仅落盘 bcrypt 哈希，`HttpOnly` 签名会话 Cookie + 登录防爆破限流；支持自定义 PEM 证书或一键自动配置 100 年 ECDSA 自签名证书。
- **双端分离与多服务器桌面管理**：服务端支持 `--api-mode` 仅暴露 API 并自动生成高强度随机密钥；配套独立的 Windows 图形化桌面管理端（`btseeder-manager.exe`，纯 Go 原生 WebView2 窗口），可集中管理多台远端 VPS 服务器。
- **极简纯色界面**：无渐变色，纯白亮色为主并支持一键切换纯色暗黑模式。

## 快速编译

```bash
# 服务端：Linux amd64 (常见 VPS)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/btseeder-linux-amd64 ./cmd/btseeder

# 服务端：Linux arm64 (如 Oracle ARM / AWS Graviton)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/btseeder-linux-arm64 ./cmd/btseeder

# 多服务器图形化管理端：Windows amd64 (无黑框桌面程序)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H=windowsgui -s -w" -o dist/btseeder-manager.exe ./cmd/btseeder-manager
```

## 启动参数与环境变量

| 参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-data` | `BT_DATA_DIR` | `./data` | 持久化目录（配置、状态、托管 Transmission 配置与下载文件） |
| `-listen` | `BT_LISTEN` | `:8080` | Web / API 监听地址 |
| `-bt-port` | `BT_PORT` | `51413` | BitTorrent TCP/UDP 监听端口 |
| `-tr-mode` | `BT_TR_MODE` | `managed` | Transmission 运行模式：`managed`（本机托管）或 `external`（外接 RPC） |
| `-tr-bin` | `BT_TR_BIN` | `transmission-daemon` | 托管模式下 `transmission-daemon` 可执行文件路径 |
| `-tr-rpc-port` | `BT_TR_RPC_PORT` | `0` | 托管模式下本地 RPC 端口（`0` 为自动分配空闲端口） |
| `-tr-rpc` | `BT_TR_RPC` | `http://127.0.0.1:9091/transmission/rpc` | 外接模式下 Transmission RPC 地址（设置后默认切换为 `external`） |
| `-tr-user` | `BT_TR_USER` | 空 | 外接模式下 Transmission RPC 用户名 |
| `-tr-pass` | `BT_TR_PASS` | 空 | 外接模式下 Transmission RPC 密码 |
| `-password` | `BT_PASSWORD` | 自动生成 | 单机模式 Web 登录密码 |
| `--api-mode` | `BT_API_MODE` | `false` | 启用纯 API 节点模式：关闭本地 Web 控制台并自动生成 API 密钥 |
| `--api-key` | `BT_API_KEY` | 自动生成 | 指定或重置 `--api-mode` 的 API 密钥 |
| `--tls` | `BT_TLS` | `false` | 启用 HTTPS（未提供自定义证书时自动生成 100 年自签名证书） |
| `--tls-self-signed` | `BT_TLS_SELF_SIGNED` | `false` | 启用 HTTPS 并自动配置 100 年自签名证书（保存于 `<data>/certs/`） |
| `--tls-cert` | `BT_TLS_CERT` | 空 | 自定义 HTTPS 证书 PEM 路径（如 `fullchain.pem`） |
| `--tls-key` | `BT_TLS_KEY` | 空 | 自定义 HTTPS 私钥 PEM 路径（如 `privkey.pem`） |
| `--tls-hosts` | `BT_TLS_HOSTS` | 自动探测 | 100 年自签名证书额外 SAN 域名/IP（逗号分隔，如 `1.2.3.4,bt.example.com`） |

### 多服务器部署（`--api-mode` + HTTPS 100年自签 + Windows 桌面管理端）

1. 在各台远端 Linux VPS 安装 `transmission-daemon`（无需手动启用其 systemd 服务，交给 `btseeder` 托管即可）：
   ```bash
   sudo apt update && sudo apt install -y transmission-daemon
   sudo systemctl disable --now transmission-daemon
   ```
2. 启动节点（推荐开启 `--tls-self-signed` 加密公网 API 通信）：
   ```bash
   ./btseeder --api-mode --tls-self-signed -listen :8443 -bt-port 51413
   ```
   若要外接已经运行的 Transmission：
   ```bash
   ./btseeder --api-mode --tls-self-signed -listen :8443 \
     -tr-mode external -tr-rpc http://127.0.0.1:9091/transmission/rpc -tr-user admin -tr-pass 'your-rpc-pass'
   ```
3. 在 Windows 本地直接双击运行 `btseeder-manager.exe`（基于系统内置 WebView2），点击「添加服务器」，填入 `https://<VPS_IP>:8443`、勾选「跳过 HTTPS 自签证书校验」并填入 API 密钥即可集中管理。

## 远端 VPS 部署示例

### 方式 1：systemd 部署（托管本机 Transmission）

```bash
sudo apt update && sudo apt install -y transmission-daemon
sudo systemctl disable --now transmission-daemon

sudo useradd -r -s /usr/sbin/nologin btseeder
sudo mkdir -p /var/lib/btseeder
sudo chown -R btseeder:btseeder /var/lib/btseeder
sudo cp btseeder-linux-amd64 /usr/local/bin/btseeder
sudo chmod +x /usr/local/bin/btseeder
sudo cp deploy/btseeder.service /etc/systemd/system/btseeder.service
sudo systemctl daemon-reload
sudo systemctl enable --now btseeder
sudo journalctl -u btseeder -n 30
```

### 方式 2：Docker 部署（内置 `transmission-daemon`）

```bash
docker build -t btseeder .
docker run -d --name btseeder --restart unless-stopped \
  -p 8080:8080 \
  -p 51413:51413/tcp \
  -p 51413:51413/udp \
  -e BT_PASSWORD="your-strong-password" \
  -v /opt/btseeder/data:/data \
  btseeder
```

> 建议在防火墙放行 BT 监听端口（默认 `51413/tcp` 与 `51413/udp`）以获得更好的 Peer 连通性与上传速度。
