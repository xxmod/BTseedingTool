# BTSeeder

轻量级 Go 自动做种工具，面向远端 Linux VPS 单二进制部署，内置纯色极简 Web 管理端。

## 核心特性

- **单二进制零依赖部署**：基于嵌入式 `anacrolix/torrent` + Go `embed.FS` 内嵌静态前端 + `CGO_ENABLED=0` 纯 Go 持久化，传一个二进制即可运行。
- **公开种子自动拉取**：内置开源合规公共 RSS 源（LinuxTracker、DistroWatch、Arch Linux 等），支持自由扩展自定义 RSS/Atom 订阅源，并支持手动添加磁力链接、`.torrent` 地址或直接上传 `.torrent` 文件。
- **Tracker 列表订阅与热注入**：内置主流 GitHub Tracker 列表（含 `XIU2/TrackersListCollection` Best/All/HTTP 与 `ngosang/trackerslist` 及官方 CDN 镜像回退）、支持自定义订阅 URL 与高优先级手动 Tracker；定时与手动更新后自动去重并热注入全部存量与新种子。
- **硬盘配额与保种保护淘汰**：支持配置本地空间上限（如 40GB），默认采用**带保护门槛的滚动淘汰**（仅淘汰满足最低保种时长且达到目标分享率或长期无上传死种超时的已完成任务；全在保护期内绝不强删），也可随时切换为**只存不删**模式。
- **月流量熔断限制**：独立配置月上传上限、月下载上限、月双向总流量上限与每月重置日（1–28 号）；任一超标立即停止全部种子与 Peer 连接、暂停自动拉新，到期自动清零并恢复做种。
- **实时 Peer 观测与限速**：实时查看全局上传/下载速度、重启保留的历史累计流量、最近 3 分钟纯色速率折线图、当前对接用户总数及每个 Peer 的客户端、实时速率与上传下载量；支持热更新全局上传/下载限速。
- **单密码安全登录**：仅落盘 bcrypt 哈希，支持环境变量/命令行初始化或首次随机生成强密码，`HttpOnly` 签名会话 Cookie + 按 IP 登录防爆破限流。
- **极简纯色界面**：无渐变色，纯白亮色为主并支持一键切换纯色暗黑模式。

## 快速编译（交叉编译到 Linux VPS）

```bash
# Linux amd64 (常见 VPS)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/btseeder-linux-amd64 ./cmd/btseeder

# Linux arm64 (如 Oracle ARM / AWS Graviton)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/btseeder-linux-arm64 ./cmd/btseeder
```

## 启动参数与环境变量

| 参数 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `-data` | `BT_DATA_DIR` | `./data` | 持久化目录（配置、状态、种子与下载文件） |
| `-listen` | `BT_LISTEN` | `:8080` | Web 管理端监听地址 |
| `-bt-port` | `BT_PORT` | `51413` | BitTorrent TCP/UDP 监听端口 |
| `-password` | `BT_PASSWORD` | 自动生成 | 首次初始化或强制重置 Web 管理密码 |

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
