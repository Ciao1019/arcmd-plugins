#!/usr/bin/env bash
# Exercise the installer with a disposable root and stubbed system commands.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export box="$tmp/root"
mkdir -p "$box/bin" "$box/system" "$box/proc"
export TMPDIR="$tmp"

# No production override for privileged destinations or OS checks.
cat > "$box/install.sh" <<'MOCK'
uname() { if [[ "$1" == -s ]]; then echo Linux; else echo "${machine:-x86_64}"; fi; }
id() { echo 0; }
getent() { [[ "${has_user:-}" == yes ]]; }
systemctl() {
    printf '%s\n' "$*" >>"$box/calls"
    case "$1" in
        --version) echo 'systemd 252' ;;
        show) echo "${state:-not-found}" ;;
        enable)
            mkdir "$box/private"
            ln -s "$box/private" "$box/data"
            if [[ "${keep_data:-}" == yes ]]; then echo note >"$box/private/test.md"; fi
            [[ "${enable:-}" != fail ]]
            ;;
    esac
}
install() {
    [[ "$5" == "$box/program" ]] || exit 10
    cp "$4" "$5"
    chmod 755 "$5"
}
curl() {
    printf '%s\n' "$*" >>"$box/calls"
    if [[ "${response:-}" == fail ]]; then echo 'HTTP/1.1 401 Unauthorized'
    else echo 'WWW-Authenticate: Basic realm="ArcSync", charset="UTF-8"'; fi
}
sleep() { :; }
MOCK
sed -e 's|^binary=.*|binary=$box/program|' \
    -e 's|^config=.*|config=$box/config|' \
    -e 's|^unit=.*|unit=$box/system/arcsync.service|' \
    -e 's|^data=.*|data=$box/data|' \
    -e 's|^private=.*|private=$box/private|' \
    -e 's|^tcp=.*|tcp=$box/proc/tcp|' \
    -e 's|\[\[ -t 1 \]\]|[[ -e "$box/tty" ]]|' \
    -e 's|3</dev/tty|3<"$box/tty"|' install.sh >>"$box/install.sh"
if grep -E '^([[:alpha:]]+)=/(etc|usr|var|proc)/' "$box/install.sh"; then exit 1; fi

printf '%s\n' '1: 0100007F:1F90 00000000:0000 0A' >"$box/proc/tcp"
printf '%s\n' '2: 00000000000000000000000000000000:1F91 00000000:0000 0A' >"$box/proc/tcp6"
for arch in amd64 arm64; do
    name=arcsync-linux-$arch
    printf '%s\n' "$arch" >"$box/bin/$name"
    (cd "$box/bin" && sha256sum "$name" >"$name.sha256")
done

run() { bash "$box/install.sh" >"$box/log" 2>&1; }
reject() { if run; then echo "Unexpected success" >&2; exit 1; fi; }
state=loaded reject </dev/null
has_user=yes reject </dev/null
machine=unknown reject </dev/null
printf 'tampered\n' >>"$box/bin/arcsync-linux-arm64"
machine=aarch64 reject </dev/null
grep -q '校验失败' "$box/log"
[[ ! -e "$box/config" && ! -e "$box/program" ]]

# Empty input selects a port. Credentials must survive systemd quoting.
cat >"$box/tty" <<'INPUT'

invalid:name
bad name
my$user
CHANGE_ME
 leading
wrong
mismatch
ab$cd"`'\%# = end
ab$cd"`'\%# = end
INPUT
enable=fail reject </dev/null
[[ ! -e "$box/config" && ! -e "$box/program" && ! -e "$box/system/arcsync.service" ]]
[[ ! -L "$box/data" && ! -e "$box/private" ]]
grep -q '^disable --now arcsync.service$' "$box/calls"

response=fail keep_data=yes reject </dev/null
[[ ! -e "$box/config" && ! -e "$box/program" && ! -e "$box/system/arcsync.service" ]]
grep -qx note "$box/data/test.md"
reject </dev/null
grep -qx note "$box/data/test.md"
rm "$box/data" "$box/private/test.md"
rmdir "$box/private"

run </dev/null
grep -Fxq 'ARCSYNC_ADDR=127.0.0.1:8082' "$box/config/env"
grep -Fxq 'ARCSYNC_USERNAME="my\$user"' "$box/config/env"
grep -Fxqf - "$box/config/env" <<'EXPECTED'
ARCSYNC_PASSWORD="ab\$cd\"\`'\\%# = end"
EXPECTED
[[ $(wc -l <"$box/config/env") -eq 4 ]]
[[ $(ls -ld "$box/config/env") == -rw-------* ]]
grep -q '端口：8082' "$box/log"
grep -q '密码：ab' "$box/log"
grep -q '云端同步 → 自托管' "$box/log"
grep -q 'https://sync.example.com/dav/' "$box/log"
grep -q '^DynamicUser=yes$' "$box/system/arcsync.service"
grep -q '^enable --now arcsync.service$' "$box/calls"
if grep -Fq 'ab$cd' "$box/calls" "$box/system/arcsync.service"; then exit 1; fi
grep -q '^amd64$' "$box/program"
cp "$box/config/env" "$box/original"
reject </dev/null
cmp "$box/config/env" "$box/original"

# No terminal. Check rejected values, occupied IPv4/IPv6 ports, and ARM selection.
rm -f "$box/tty" "$box/program" "$box/config/env" "$box/system/arcsync.service" "$box/data"
rmdir "$box/config" "$box/private"
printf 'arm64\n' >"$box/bin/arcsync-linux-arm64"
machine=aarch64 run <<'INPUT'
-1
65536
8080
8081
09123
user
pass
pass
INPUT
grep -q '^arm64$' "$box/program"
grep -q '^ARCSYNC_ADDR=127.0.0.1:9123$' "$box/config/env"
[[ $(grep -c '已被占用' "$box/log") == 2 ]]
if grep -q '密码：pass' "$box/log"; then exit 1; fi

# Test the actual archive generation with tiny stand-ins. Never build in the checkout.
mkdir -p "$tmp/build/bin/ArcSync/bin" "$tmp/extracted"
cp package.sh install.sh Dockerfile "$tmp/build/"
sed 's/CHANGE_ME/local-password/' compose.yaml >"$tmp/build/compose.yaml"
echo '# local-password' >>"$tmp/build/compose.yaml"
cd "$tmp/build"
echo private >bin/ArcSync/bin/stale
cat >go <<'MOCK'
#!/bin/sh
set -eu
while [ "$1" != -o ]; do shift; done
printf '%s\n' "$GOARCH" >"$2"
MOCK
chmod +x go
PATH="$PWD:$PATH" bash package.sh
(cd bin && sha256sum -c SHA256SUMS.txt)
bash bin/ArcSync-install.sh --check
tar -xzf bin/ArcSync-compose.tar.gz -C "$tmp/extracted"
cd "$tmp/extracted/ArcSync"
[[ ! -e bin/stale && ! -e install.sh ]]
[[ $(ls -ld compose.yaml) == -rw-------* ]]
grep -q 'CHANGE_ME' compose.yaml
grep -q '^FROM scratch$' Dockerfile
grep -Fq '/bin/arcsync-linux-${TARGETARCH} /arcsync' Dockerfile
if grep -Eq 'local-password|--from=build|golang:' compose.yaml Dockerfile; then exit 1; fi
(cd bin && sha256sum -c ./*.sha256)
printf 'ArcSync installer and release smoke tests passed.\n'
