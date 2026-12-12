#!/usr/bin/env bash
# Install the bundled binary on a Linux host running systemd.
set +ax
set -euo pipefail
umask 077
unset username password confirm

binary=/usr/local/bin/arcsync
config=/etc/arcsync
unit=/etc/systemd/system/arcsync.service
data=/var/lib/arcsync
private=/var/lib/private/arcsync
tcp=/proc/net/tcp

fail() { printf '安装中止：%s\n' "$*" >&2; exit 1; }

cleanup() {
    set +e
    rm -rf -- "$tmp"
    [[ -n "$rollback" ]] || return 0
    if [[ "$rollback" == service ]]; then
        if ! systemctl disable --now arcsync.service; then
            printf '未能停止服务，已保留安装文件。请检查 systemctl status arcsync。\n' >&2
            return
        fi
        # DynamicUser may have left a link to an empty private directory.
        # Never delete user data, even if the startup check failed.
        if [[ -L "$data" && "$data" -ef "$private" ]]; then
            rmdir "$private" 2>/dev/null && rm -f -- "$data"
        else
            rmdir "$data" 2>/dev/null
        fi
    fi
    rm -f -- "$unit" "$binary" "$config/env"
    rmdir "$config"
    systemctl daemon-reload
}

check_host() {
    [[ $(uname -s) == Linux && $(id -u) == 0 ]] || fail '请在 Linux VPS 上使用 sudo bash 运行。'
    for cmd in awk curl getent install sed sha256sum systemctl; do
        command -v "$cmd" >/dev/null || fail "缺少命令 $cmd"
    done
    version=$(systemctl --version | awk 'NR==1 {print $2}')
    [[ "$version" =~ ^[0-9]+$ && "$version" -ge 235 ]] || fail '需要 systemd 235 或更高版本。'
    [[ $(systemctl show --property=LoadState --value arcsync.service) == not-found ]] ||
        fail '已存在 arcsync.service 或 systemd 不可用。'
    if getent passwd arcsync >/dev/null || getent group arcsync >/dev/null; then
        fail '已有名为 arcsync 的用户或组，请先检查。'
    fi
    for path in "$binary" "$config" "$unit" "$data" "$private"; do
        [[ ! -e "$path" && ! -L "$path" ]] || fail "已有 $path，未覆盖。"
    done
    [[ -r "$tcp" ]] || fail '无法检查本机 TCP 端口。'
}

stage_binary() {
    case $(uname -m) in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) fail '仅支持 Linux amd64 和 arm64。' ;;
    esac
    src=$(cd -- "$(dirname -- "$0")" && pwd)/bin/arcsync-linux-$arch
    [[ -f "$src" && -f "$src.sha256" ]] || fail "缺少 $src 或其 SHA-256 校验文件。"
    cp "$src" "$tmp/arcsync"
    hash=$(awk 'NR==1 {print $1}' "$src.sha256")
    [[ "$hash" =~ ^[0-9a-fA-F]{64}$ ]] &&
        printf '%s  arcsync\n' "$hash" | (cd "$tmp" && sha256sum -c - >/dev/null) ||
        fail '安装包校验失败，请重新获取安装包。'
}

# Linux exposes listening sockets in state 0A with a hexadecimal port.
choose_port() {
    local input
    local -a tables=("$tcp")
    if [[ -r ${tcp}6 ]]; then tables+=("${tcp}6"); fi
    while true; do
        printf '监听端口（1024–65535，回车自动选择）：'
        IFS= read -r input <&3 || fail '未输入端口。'
        if [[ -n "$input" ]]; then
            if [[ ! "$input" =~ ^[0-9]{1,5}$ ]] || ((10#$input < 1024 || 10#$input > 65535)); then
                printf '端口无效，请重试。\n'
                continue
            fi
            input=$((10#$input))
        fi
        port=$(awk -v wanted="$input" '
            $4 == "0A" {split($2,p,":"); used[toupper(p[2])]=1}
            END {
                if (wanted) {if (!used[sprintf("%04X",wanted)]) print wanted; exit}
                for (i=8080; i<=65535; i++) if (!used[sprintf("%04X",i)]) {print i; exit}
                for (i=1024; i<8080; i++) if (!used[sprintf("%04X",i)]) {print i; exit}
            }' "${tables[@]}")
        if [[ -n "$port" ]]; then break; fi
        [[ -n "$input" ]] || fail '找不到可用端口。'
        printf '端口 %s 已被占用，请重试。\n' "$input"
    done
    printf '监听地址为 127.0.0.1:%s\n' "$port"
}

credentials() {
    local confirm
    while true; do
        printf '同步账号：'
        IFS= read -r username <&3 || fail '未输入账号。'
        [[ -n "$username" && "$username" != *[:[:space:][:cntrl:]]* ]] && break
        printf '账号不能为空，也不能包含空白或冒号。\n'
    done
    while true; do
        printf '同步密码（输入时不可见）：'
        IFS= read -rs password <&3 || fail '未输入密码。'
        printf '\n'
        if [[ "$password" == CHANGE_ME || -z "$password" || "$password" == [[:space:]]* || "$password" == *[[:space:]] || "$password" == *[[:cntrl:]]* ]]; then
            printf '密码不能为空或使用 CHANGE_ME。请去掉首尾空格和控制字符。\n'
            continue
        fi
        printf '再次输入密码：'
        IFS= read -rs confirm <&3 || fail '未确认密码。'
        printf '\n'
        [[ "$password" == "$confirm" ]] && break
        printf '两次密码不一致，请重试。\n'
    done
}

# EnvironmentFile double-quoted values are parsed by systemd, never sourced.
write_variable() {
    printf '%s="' "$1"
    printf '%s' "$2" | sed 's/[\\"$`]/\\&/g'
    printf '"\n'
}

install_service() {
    # Reserving the config directory prevents concurrent installs.
    mkdir -m 700 "$config"
    rollback=files
    {
        write_variable ARCSYNC_USERNAME "$username"
        write_variable ARCSYNC_PASSWORD "$password"
        printf 'ARCSYNC_ADDR=127.0.0.1:%s\nARCSYNC_DATA=%s\n' "$port" "$data"
    } >"$config/env"
    chmod 600 "$config/env"
    install -D -m 755 "$tmp/arcsync" "$binary"
    cat >"$unit" <<UNIT
[Unit]
Description=ArcSync for ArcMD
After=network.target

[Service]
User=arcsync
DynamicUser=yes
StateDirectory=arcsync
StateDirectoryMode=0700
EnvironmentFile=$config/env
ExecStart=$binary
Restart=on-failure
RestartSec=3
UMask=0077
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
CapabilityBoundingSet=

[Install]
WantedBy=multi-user.target
UNIT
    chmod 644 "$unit"
    systemctl daemon-reload
    rollback=service
    systemctl enable --now arcsync.service
    # Never send credentials to a port that another process could have claimed.
    for attempt in {1..10}; do
        if [[ $(curl -q -sI --noproxy '*' --max-time 2 "http://127.0.0.1:$port/dav/") == *'Basic realm="ArcSync"'* ]] &&
            systemctl is-active --quiet arcsync.service; then
            rollback=
            return
        fi
        sleep 1
    done
    fail '服务启动检查失败，请运行 journalctl -u arcsync.service -n 30 查看原因。'
}

[[ $# == 0 ]] || fail '请直接使用 sudo bash install.sh。'
check_host
tmp=$(mktemp -d)
rollback=
trap cleanup EXIT
stage_binary
if { exec 3</dev/tty; } 2>/dev/null; then
    # Avoid exposing plaintext credentials in logs when stdout is redirected.
    if [[ -t 3 ]]; then exec >/dev/tty; fi
else
    exec 3<&0
fi
choose_port
credentials
exec 3<&-
check_host
install_service
printf '\nArcSync 已启动并设置开机自启。请妥善保管以下信息。\n'
printf '账号：%s\n端口：%s\n' "$username" "$port"
if [[ -t 1 ]]; then printf '密码：%s\n' "$password"; fi
printf '请自行配置 HTTPS 反向代理，保留 /dav/ 路径，转发到 http://127.0.0.1:%s。\n' "$port"
printf 'ArcMD → 云端同步 → 自托管，填写反代域名（如 sync.example.com）、账号和密码。\n'
printf '若没有自托管选项，选择 WebDAV，地址填 https://sync.example.com/dav/（替换为你的域名），远端目录保留 ArcMD。\n'
