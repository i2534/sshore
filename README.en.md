# sshore

[简体中文](README.md) | **English**

A cross-platform desktop manager for **SSH port forwarding**, **remote file sync**, and **SFTP**. Built with **Wails v2 (Go) + Vue 3**, reusing your system OpenSSH (keys / `ssh-agent` / `~/.ssh/config`) without storing credentials.

## Screenshots

| Port Forwarding | File Sync |
| :---: | :---: |
| ![Port Forwarding](docs/images/forward.png) | ![File Sync](docs/images/sync.png) |
| **Dual-Pane SFTP** | **Settings & Updates** |
| ![Dual-Pane SFTP](docs/images/sftp.png) | ![Settings & Updates](docs/images/settings.png) |

## Features

- **SSH Port Forwarding**: Local (`-L`), remote (`-R`), dynamic SOCKS (`-D`), and jump host (`-J`); modal rule editor, one-click `ssh` command import, and automatic reconnect with backoff.
- **Dual-Pane SFTP**: Powered by the `gosftp` pooled subsystem (`pkg/sftp`) with byte-level progress, batch cancellation, retry, and `.part` resume; multi-select, drag-and-drop (cross-pane & from OS), context copy submenu, location presets/bookmarks/recents, and recursive search.
- **Remote File Sync**: Mirrors remote directories or single files locally using `inotifywait` with automatic polling fallback, exclude patterns, max depth, conflict resolution dialog, and delete confirmation.
- **Auto-Update**: Checks GitHub Releases or a custom mirror API with SHA256 verification, HTTP Range resume, exponential-backoff retries, and automatic rollback on failure.
- **UI & Logging**: Soft dark / light / system themes, adjustable scale and Latin/CJK fonts, and per-view filtered log panels (`HH:mm:ss` inline with full timestamp on hover).

## Installation

Download the archive for your platform from [GitHub Releases](https://github.com/i2534/sshore/releases), extract, and run:

- **Linux**: `sshore-<version>-linux-amd64.tar.gz` (requires `libwebkit2gtk-4.1-0` and `ssh`)
- **Windows**: `sshore-<version>-windows-amd64.zip` (requires OpenSSH `ssh.exe`; run in an interactive desktop session)

Authentication is delegated entirely to OpenSSH — configure SSH keys or `ssh-agent` before connecting.

## Configuration

- Reads `~/.ssh/config` (read-only) to list available hosts.
- Stores settings and rules in:
  - Linux: `~/.config/sshore/sshore.toml`
  - Windows: `%APPDATA%\sshore\sshore.toml`
- Stores SFTP location presets in `presets.toml` alongside `sshore.toml` (seeded once on first launch with `Home / Desktop / Downloads / Documents / Root` for both local and remote panes, never overwritten afterward).

See [docs/configuration.md](docs/configuration.md) (Chinese) for the full configuration reference, SFTP backend switching, and manual upgrade instructions.

## Build & Test

```bash
# Dev mode (hot reload)
wails dev

# Production builds (stripped + UPX by default; pass COMPRESS=0 to skip UPX)
make both       # Linux + Windows amd64
make linux      # Linux amd64 only
make windows    # Windows amd64 only (embeds icon)

# Full CI check (frontend build + go vet + go test -race + vitest)
make ci

# Local sshd E2E tests (requires sshd, ssh-keygen, python3)
make e2e
```

## Documentation

- [Configuration Guide](docs/configuration.md) — `sshore.toml`, `presets.toml`, SFTP backends, auto-update, and FAQ
- [Architecture](docs/architecture.md) — Directory layout, Go packages, and Vue modules
- [Development](docs/development.md) — Prerequisites, `make` targets, testing, and CI/release pipeline
