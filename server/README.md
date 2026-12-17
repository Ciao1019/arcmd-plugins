# ArcSync 自托管同步服务

ArcSync 为 ArcMD 的[云端同步插件](../plugins/cloud-sync)提供一个单账号的 WebDAV 端点。纯 Go，文件直接写入磁盘，无需数据库或管理页面。选择一种部署方式，然后自行配置 HTTPS 反向代理。

## 在 Linux 上安装

支持 amd64 和 arm64。将命令里的 `server-vX.Y.Z` 替换为 [Releases](https://github.com/Ciao1019/arcmd-plugins/releases) 中实际发布的服务端标签。首次发版前可从源码构建。

### 宿主机

在装有 Bash、curl 和 systemd 235+ 的 VPS 上执行整段命令。已用 root 登录时可去掉 `sudo`。脚本仅用于首次安装，不会覆盖已有部署。

```bash
(
  set -eu
  base=https://github.com/Ciao1019/arcmd-plugins/releases/download/server-vX.Y.Z
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  cd "$tmp"
  curl -fsSLO "$base/SHA256SUMS.txt"
  curl -fsSLO "$base/ArcSync-install.sh"
  grep '  ArcSync-install\.sh$' SHA256SUMS.txt | sha256sum -c -
  sudo bash ArcSync-install.sh
)
```

选择监听端口（回车自动选择），输入账号，再输入两次密码。脚本启用 `arcsync.service` 并在终端显示端口、账号和密码，请避免录屏。配置文件为 `/etc/arcsync/env`，修改后执行 `sudo systemctl restart arcsync`。

### Docker Compose

在空目录执行以下命令，解压后的构建过程使用包内二进制，无需下载 Go 镜像。

```bash
(
  set -eu
  base=https://github.com/Ciao1019/arcmd-plugins/releases/download/server-vX.Y.Z
  curl -fsSLO "$base/SHA256SUMS.txt"
  curl -fsSLO "$base/ArcSync-compose.tar.gz"
  grep '  ArcSync-compose\.tar\.gz$' SHA256SUMS.txt | sha256sum -c -
  mkdir ArcSync
  tar -xzf ArcSync-compose.tar.gz
)
```

编辑 `ArcSync/compose.yaml` 的 `ARCSYNC_USERNAME` 和 `ARCSYNC_PASSWORD`，再到 `ArcSync/` 下运行 `docker compose up -d --build`。账号不能含空白或冒号，密码不能留空、带首尾空白或使用 `CHANGE_ME`。Compose 中的字面量 `$` 请写作 `$$`。配置含明文凭据，请限制访问，勿提交到仓库。

## 接入 ArcMD

1. 用独立域名（例如 `sync.example.com`）和有效的 HTTPS 证书，反代到本机 `http://127.0.0.1:8080`，宿主机安装请换成实际端口。服务使用 HTTP Basic 认证，切勿把明文端口暴露到公网。
2. 原样转发 `/dav/` 及其子路径，保留认证、条件请求头和 ETag，允许 `PROPFIND`、`MKCOL`、`GET`、`HEAD`、`PUT`、`DELETE`、`OPTIONS`。关闭重定向和缓存。单文件上限为 60 MiB，请相应调整代理的请求体限制。
3. 在各台设备的「云端同步」中选择「自托管」，填写 `sync.example.com`、账号、密码。域名不带协议、路径或末尾斜杠。若插件尚无该选项，选「WebDAV」，填写完整地址 `https://sync.example.com/dav/` 和相同凭据，远端目录保留 `ArcMD`，勾选要同步的空间。
4. 点击「测试连接」，成功后点「立即同步」。自动同步由插件控制。

## 备份与升级

同一数据目录只运行一个进程。服务仅实现云端同步需要的 WebDAV 子集，不支持通用网盘的锁定和移动操作。数据以明文保存，删除也会同步。定期停服备份完整数据目录，包括隐藏文件。宿主机使用 `/var/lib/arcsync/`（备份其实际内容），Compose 使用 `ArcSync/data/`。

升级前先备份。宿主机从同一标签下载对应架构的 `arcsync-linux-amd64` 或 `arcsync-linux-arm64`，按上述方式核对 `SHA256SUMS.txt` 后，停服替换 `/usr/local/bin/arcsync` 并保留执行权限。Compose 在新目录解包，将新版 `bin/`、`Dockerfile` 和 `.dockerignore` 复制到原目录，保留配置与数据，重新构建并启动。

## 从源码构建

在 `server/` 下使用 Go 1.25+ 运行 `bash package.sh`，产物在 `bin/`，可直接使用其中的安装脚本或 Compose 包。服务端独立发版，不进入插件市场索引。

```bash
go vet ./...
go test ./...
bash integration/install_test.sh
bash package.sh
(cd bin && sha256sum -c SHA256SUMS.txt)
bash bin/ArcSync-install.sh --check
```
