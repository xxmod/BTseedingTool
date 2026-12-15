# BTSeeder

轻量级 Go 自动做种工具，面向远端 Linux VPS 单二进制部署，内置纯色极简 Web 管理端。

## 核心特性

- **单二进制零依赖部署**：基于嵌入式 `anacrolix/torrent` + Go `embed.FS` 内嵌静态前端 + `CGO_ENABLED=0` 纯 Go 持久化，传一个二进制即可运行。
- **多格式 BT / PT 订阅源自动拉取**：内置开源合规公共源（LinuxTracker、DistroWatch、Arch Linux、Internet Archive），全面兼容 **RSS 2.0、Atom、Torznab（Jackett/Prowlarr）、NexusPHP（PT 站）、Nyaa、Internet Archive（集合 RSS / AdvancedSearch JSON / 详情页）、`torrent:`/`bt:` 扩展标签、JSON API、HTML 目录/列表页与纯文本列表**，自动转码 **GBK / GB18030 / Big5**，并支持为单个订阅源配置可选 `Cookie` / `User-Agent`；手动添加支持 v1/v2（BEP 52）磁力链接、纯 40 位 Hex / 32 位 Base32 / 64 位 v2 InfoHash、`archive.org/details/<id>`、`.torrent` URL 及文件上传。
- **按“高下载者 / 低做种者”自动优先选种**：自动提取 Nyaa、Torznab（支持由 `peers - seeders` 推算）、JSON API 及正文中的做种者/下载者数，跨源汇总后优先挑选下载者多、做种者少（且排除 0 做种死种）的高上传潜力新种，并支持配置最少做种者、最少下载者与最多做种者门槛（不误杀无人数统计的开源源）。
- **Tracker 列表订阅与双层 PT 安全防线**：内置主流 GitHub Tracker 列表（含 `XIU2/TrackersListCollection` Best/All/HTTP 与 `ngosang/trackerslist` 及官方 CDN 镜像回退）、支持自定义订阅 URL 与高优先级手动 Tracker；自动识别 `private=1` 私有种子及**带有 PT 标识的订阅源**并严格禁止注入公共 Tracker；支持一键开启 **全局 PT 安全模式**（热重建引擎彻底关闭 DHT / PEX 与全部公共 Tracker 同步及注入，仅保留种子自带 Tracker），日志中的 `passkey`/`token` 自动脱敏。
- **硬盘配额与保种保护淘汰**：支持配置本地空间上限（如 40GB），默认采用**带保护门槛的滚动淘汰**（仅淘汰满足最低保种时长且达到目标分享率或长期无上传死种超时的已完成任务；全在保护期内绝不强删），也可随时切换为**只存不删**模式。
- **月流量熔断限制**：独立配置月上传上限、月下载上限、月双向总流量上限与每月重置日（1–28 号）；任一超标立即停止全部种子与 Peer 连接、暂停自动拉新，到期自动清零并恢复做种。
- **实时 Peer 观测与限速**：实时查看全局上传/下载速度、重启保留的历史累计流量、最近 3 分钟纯色速率折线图、当前对接用户总数及每个 Peer 的客户端、实时速率与上传下载量；支持热更新全局上传/下载限速。
- **单密码安全登录**：仅落盘 bcrypt 哈希，支持环境变量/命令行初始化或首次随机生成强密码，`HttpOnly` 签名会话 Cookie + 按 IP 登录防爆破限流。
- **双端分离与多服务器桌面管理**：服务端支持 `--api-mode` 仅暴露 API 并自动生成高强度随机密钥（关闭本地 Web 控制台）；配套独立的 Windows 图形化桌面管理端（`btseeder-manager.exe`，纯 Go 原生 WebView2 窗口，无需打开浏览器），可集中添加、测试与管理多台远端 VPS 服务器，实时聚合全局总速率、总流量、磁盘与单节点控制。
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
| `-data` | `BT_DATA_DIR` | `./data` | 持久化目录（配置、状态、种子与下载文件） |
| `-listen` | `BT_LISTEN` | `:8080` | Web / API 监听地址 |
| `-bt-port` | `BT_PORT` | `51413` | BitTorrent TCP/UDP 监听端口 |
| `-password` | `BT_PASSWORD` | 自动生成 | 单机模式 Web 登录密码 |
| `--api-mode` | `BT_API_MODE` | `false` | 启用纯 API 节点模式：关闭本地 Web 控制台并自动生成 API 密钥 |
| `--api-key` | `BT_API_KEY` | 自动生成 | 指定或重置 `--api-mode` 的 API 密钥 |
| `--tls` | `BT_TLS` | `false` | 启用 HTTPS（未提供自定义证书时自动生成 100 年自签名证书） |
| `--tls-self-signed` | `BT_TLS_SELF_SIGNED` | `false` | 启用 HTTPS 并自动配置 100 年自签名证书（保存于 `<data>/certs/`） |
| `--tls-cert` | `BT_TLS_CERT` | 空 | 自定义 HTTPS 证书 PEM 路径（如 `fullchain.pem`） |
| `--tls-key` | `BT_TLS_KEY` | 空 | 自定义 HTTPS 私钥 PEM 路径（如 `privkey.pem`） |
| `--tls-hosts` | `BT_TLS_HOSTS` | 自动探测 | 100 年自签名证书额外 SAN 域名/IP（逗号分隔，如 `1.2.3.4,bt.example.com`） |

### 多服务器部署（`--api-mode` + HTTPS 100年自签 + Windows 桌面管理端）

1. 在各台远端 VPS 上启动节点（推荐开启 `--tls-self-signed` 加密公网 API 通信）：
   ```bash
   ./btseeder --api-mode --tls-self-signed -listen :8443 -bt-port 51413
   ```
   首次启动会在控制台打印自动生成的 `API 密钥` 以及 100 年自签名证书的 SHA-256 指纹与到期时间（证书保存在 `<data>/certs/` 并自动复用）。
2. 在 Windows 本地直接双击运行 `btseeder-manager.exe`（基于系统内置 WebView2，无需打开浏览器），点击「添加服务器」，填入 `https://<VPS_IP>:8443`、勾选「跳过 HTTPS 自签证书校验」并填入 API 密钥即可安全集中管理。

首次启动若未设置密码，程序会自动生成 16 位随机密码并在终端打印一次；登录 Web 端后可在「设置 -> 修改登录密码」中修改。

## 远端 VPS 部署示例

### 方式 1：systemd 单二进制部署

```bash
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

### 方式 2：Docker 部署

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

> 建议在公网 VPS 上配合 Caddy / Nginx 反向代理开启 HTTPS 访问 Web 管理端，并在防火墙放行 BT 监听端口（默认 `51413/tcp` 与 `51413/udp`）以获得更好的 Peer 连通性。
