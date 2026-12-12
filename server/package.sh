#!/usr/bin/env bash
# Produce both offline releases from one clean set of Linux binaries.
set -euo pipefail
cd "$(dirname "$0")"
export GOWORK=off CGO_ENABLED=0 GOOS=linux COPYFILE_DISABLE=1
# Don't record the builder's user or group in either archive.
if tar --version | grep -q 'GNU tar'; then
    archive=(tar --numeric-owner --owner=0 --group=0 --sort=name --mtime=@0)
else
    archive=(tar --numeric-owner --uid 0 --gid 0)
fi
mkdir -p bin
tmp=$(mktemp -d bin/.package.XXXXXXXX)
trap 'rm -rf -- "$tmp"' EXIT
bundle=$tmp/ArcSync
mkdir -p "$bundle/bin"
sha=(sha256sum)
if ! command -v sha256sum >/dev/null; then sha=(shasum -a 256); fi
for arch in amd64 arm64; do
    target=arcsync-linux-$arch
    GOARCH="$arch" go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$bundle/bin/$target" .
    (cd "$bundle/bin" && "${sha[@]}" "$target" >"$target.sha256")
done

# The working Compose file may contain credentials anywhere in the YAML.
# Release artifacts are built from a clean example, never a local deployment.
cat >"$bundle/compose.yaml" <<'COMPOSE'
services:
  arcsync:
    build: .
    restart: unless-stopped
    environment:
      ARCSYNC_USERNAME: "arcmd"
      ARCSYNC_PASSWORD: "CHANGE_ME"
    ports:
      - "127.0.0.1:8080:8080"
    volumes:
      - ./data:/data
    read_only: true
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true
    stop_grace_period: 20s
COMPOSE
chmod 600 "$bundle/compose.yaml"
# Reuse the runtime stage. The offline context supplies the prebuilt executable.
awk '/^FROM scratch$/ {runtime=1} runtime {sub("--from=build ", ""); print}' Dockerfile >"$bundle/Dockerfile"
printf '%s\n' '**' '!bin/arcsync-linux-amd64' '!bin/arcsync-linux-arm64' >"$bundle/.dockerignore"
"${archive[@]}" -czf "$tmp/ArcSync-compose.tar.gz" -C "$tmp" ArcSync

out=$tmp/ArcSync-install.sh
cat >"$out" <<'HEADER'
#!/usr/bin/env bash
# Standalone Linux installer. Use --check to verify the embedded executables.
set -euo pipefail
[[ $# == 0 || ($# == 1 && "$1" == --check) ]] || { echo 'Usage: bash ArcSync-install.sh [--check]' >&2; exit 2; }
umask 077
tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT
base64 -d <<'PAYLOAD' | tar -xzf - -C "$tmp_dir"
HEADER
"${archive[@]}" -czf - install.sh -C "$bundle" bin | base64 | fold -w 96 >>"$out"
cat >>"$out" <<'FOOTER'

PAYLOAD
if [[ "${1:-}" == --check ]]; then
    (cd "$tmp_dir/bin" && sha256sum -c ./*.sha256)
else
    bash "$tmp_dir/install.sh"
fi
FOOTER
chmod 755 "$out"
mv "$bundle"/bin/arcsync-linux-{amd64,arm64} "$out" "$tmp/ArcSync-compose.tar.gz" bin/
(cd bin && "${sha[@]}" ArcSync-install.sh ArcSync-compose.tar.gz arcsync-linux-{amd64,arm64} >SHA256SUMS.txt)
