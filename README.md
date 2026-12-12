# ArcMD Plugins

Official plugin marketplace and WASM (`GOOS=wasip1 GOARCH=wasm`) plugins for [ArcMD](https://github.com/Ciao1019/ArcMD).

## Repository Layout

- `plugins/` — Official first-party plugins maintained in this repository:
  - `plugins/cloud-sync` (`dev.arcmd.cloud-sync`) — Incremental 3-way sync via S3-compatible storage (R2 / OSS / COS / MinIO), WebDAV, or a self-hosted ArcMD endpoint (HTTPS, `/dav/`, root `ArcMD`).
  - `plugins/image-host` (`dev.arcmd.image-host`) — Auto-upload pasted/dropped images to S3 or custom HTTP image hosts and insert remote URLs.
- `community/` — Reserved for community plugin listing manifests.
- `scripts/build_catalog.go` — Compiles all `plugins/*` into reproducible `.wasm` + `.zip` packages and generates `dist/index.json`.

## Self-hosted sync

[自托管部署指南](plugins/cloud-sync/SELF_HOSTED.md) · Installation, HTTPS proxy setup, first sync and troubleshooting.

In **云端同步 → 同步方式 → 自托管**, enter the domain (e.g. `sync.example.com` or `sync.example.com:8443`), username and password. The plugin connects to `https://<domain>/dav/` with HTTP Basic authentication and stores spaces under `ArcMD/`. Use a trusted HTTPS reverse proxy that forwards WebDAV methods and the Authorization header. For a custom URL or root directory, use the WebDAV option.

Check the selected spaces on each device before syncing. On a new device, use the existing remote space picker to pull your spaces. On older ArcMD versions without support for separate space selections and credential resets, use WebDAV mode with the same URL and root instead. Clear saved credentials before changing servers.

## Release Architecture

Plugin binaries and marketplace assets are published exclusively via **GitHub Releases** (keeping the main ArcMD repository releases focused on desktop installers):

1. Each plugin version gets an immutable release tagged `<id>-v<version>` containing `<id>-<version>.zip`. Modifying code without bumping `"version"` is rejected by CI.
2. A rolling `catalog` release stores `index.json`, fetched by ArcMD's built-in plugin marketplace (`https://github.com/Ciao1019/arcmd-plugins/releases/download/catalog/index.json`) with SHA-256 verification before installation.

## Local Build & Test

```sh
go test -v ./...
go run ./scripts/build_catalog.go
```

Outputs are written to `dist/`:

- `dist/<id>-<version>.zip`
- `dist/index.json`
- `dist/releases.tsv`
