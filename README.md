# Focusd

[![Version](https://img.shields.io/github/v/release/0xarchit/focusd?style=for-the-badge&logo=github&logoColor=white&labelColor=000000&color=000000)](https://github.com/0xarchit/focusd/releases)
[![Build Status](https://img.shields.io/github/actions/workflow/status/0xarchit/focusd/release.yml?style=for-the-badge&logo=githubactions&logoColor=white&labelColor=000000&color=000000)](https://github.com/0xarchit/focusd/actions)
[![Downloads](https://img.shields.io/github/downloads/0xarchit/focusd/total?style=for-the-badge&logo=rolldown&logoColor=white&labelColor=000000&color=000000)](https://github.com/0xarchit/focusd/releases)  
[![License](https://img.shields.io/badge/License-MIT-000000.svg?style=for-the-badge&logo=apache&logoColor=white&labelColor=000000&color=000000)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-000000.svg?style=for-the-badge&logo=go&logoColor=white&labelColor=000000&color=000000)](https://go.dev)
![Platform](https://img.shields.io/badge/Platform-Windows_x64-000000.svg?style=for-the-badge&logo=nsis&logoColor=white&labelColor=000000&color=000000)

<p align="center">
  <img src="website/assets/focusd-icon.svg" width="128" alt="focusd icon">
</p>

<h3 align="center">Privacy-First Digital Wellbeing for Windows</h3>

<p align="center">
  <strong>Track your screen time. Own your data. No cloud required.</strong><br/>
  <a href="https://focusd.0xarchit.is-a.dev">focusd.0xarchit.is-a.dev</a>
</p>

---

## Overview

Focusd is a native Windows **screen time tracker** and **digital wellbeing** tool written in Go. A lightweight background daemon (`focusd_daemon.exe`) polls the foreground window via Win32 syscalls and records per-app and per-browser-tab usage into a local SQLite database. A separate CLI/TUI binary (`focusd.exe`) renders dashboards, manages limits, and controls the daemon over a local TCP IPC channel.

Focusd includes a Pomodoro timer, break reminders, and daily per-app time limits. Usage data stays on your machine. Focusd contacts GitHub when you request an update.

---

## Quick Start

Download `focusd_setup.exe` for Windows x64 and run it. The v3.1.3 installer is about 30 MB, and the portable ZIP is about 19 MB. To use the portable build, extract both executables to the same folder and run `focusd.exe`. [Latest release](https://github.com/0xarchit/focusd/releases/latest)

The NSIS installer (`installer.nsi`) installs both binaries to `%APPDATA%\focusd`, adds that directory to your user `PATH`, and registers Focusd in **Add/Remove Programs**. On a fresh install, starting at sign-in and launching the daemon immediately are separate options, both off by default. A silent fresh install leaves both off. Upgrades preserve your sign-in startup setting.

Open a new terminal and type `focusd` to launch the TUI. Run `focusd start` to start tracking manually.

---

## Features

### Interactive TUI
Launching `focusd` with no arguments opens a Bubble Tea / Lipgloss terminal UI with five tabs: **Dashboard**, **Stats**, **Focus**, **Limits**, **Settings**. Mouse and alt-screen are enabled; minimum terminal size is 80×24. Press `?` for the full key-binding overlay.

### Background daemon
`focusd_daemon.exe` is built with the `-H=windowsgui` linker flag so it runs with no console window. It polls the active window every **5 seconds** (configurable 1–60s), batches sessions to SQLite every **5 minutes**, persists bounded active checkpoints on a throttled heartbeat (so a crash recovers cleanly), enforces retention every hour, and checks Pomodoro / break / app-limit conditions every 5 seconds.

### Per-app and per-browser tracking
The daemon reads the foreground title and verified process identity, resolving frame-hosted app windows when possible. App sessions are written to the `sessions` table; daily totals are upserted into `apps_daily`. When the foreground process is a recognised browser, the cleaned window **title** (not URL) is upserted into `browsing_daily`.

### Smart browser-tab grouping
Tab titles are matched against 74 hard-coded categories (91 pattern strings) in `coreapi/app_groups.go` and grouped under a parent (YouTube, GitHub, LeetCode, ChatGPT, Claude, Notion, Figma, AWS, Coursera, Discord, Gmail, Reddit, and so on). Sub-entries are listed under each category in stats output.

### Default browser detection
`chrome`, `firefox`, `msedge`, `brave`, `opera`, `vivaldi`, `waterfox`, `arc`, `iexplore`, `safari`, `whale`, `yandex`, `thorium`, `librewolf`, `chromium`, `floorp`, `zen`. Add others with `focusd browser add <name>.exe`.

### Pomodoro timer
The timer is persisted in SQLite so state survives across processes; an existing `pomodoro.json` is migrated. Default 25 minutes; configurable up to 1440 minutes. Completion uses a Windows notification.

### System date and time changes

Tracking resumes when the daemon starts after a reboot. When Focusd detects a clock jump while running, it closes the active interval at the last reliable sample and starts a new interval. A large date jump can hold automatic history cleanup. Review the affected rows in Settings before resuming cleanup.

### Break reminders
When enabled, the daemon notifies after a configurable number of minutes of continuous use (default 60). The reminder can be snoozed for the global snooze duration (default 60 min).

### Daily app time limits
Set per-executable limits (`focusd limit chrome.exe 60`). The daemon notifies once when the day's usage exceeds the limit; the snooze button suppresses repeats for the snooze window. Limits reset at local midnight.

### Whitelist
Whitelisted executables are skipped entirely by the tracker (never recorded).

### Data export
Export all history from Settings, or the selected date range with `e` in Stats. CSV and JSON files go to the Windows Downloads folder, with `%USERPROFILE%\Downloads` as a fallback when the configured destination fails private-file validation, such as when its path includes a reparse point or its volume lacks persistent ACLs. Exports require a volume that enforces Windows ACLs and use atomic replacement. Focusd escapes CSV text to prevent spreadsheet formulas. You can also open the SQLite database directly at `%APPDATA%\focusd\focusd.db`.

### Auto-update
`focusd update` checks the latest GitHub release, verifies the downloaded installer, and runs it silently. The daemon stops before installation and normally restarts when setup finishes. Run `focusd status` after setup to check tracking. If setup stopped early, the status notice tells you how to resume. The installer runs with per-user permissions.

If an older updater reports `verify daemon shutdown`, close any open Focusd terminal windows, run `focusd stop`, wait for the daemon to exit, then retry `focusd update`.

> **Verification.** The auto-updater verifies the installer against `checksums.txt` and keeps it locked until it exits. You can use the same SHA-256 checksums for manual downloads. Releases with GitHub build provenance also support `gh attestation verify .\focusd_setup.exe -R 0xarchit/Focusd`. Pass the portable ZIP filename to verify that download. Windows releases are unsigned, so SmartScreen may show an unknown publisher prompt.

### Returning to v1.0.x after an upgrade

The older writer needs the original database layout. Before reinstalling v1.0.x:

1. Close the Focusd terminal and stop tracking with `focusd stop`. Wait for `focusd_daemon.exe` to exit. Keep Focusd stopped while moving the database.
2. Look in `%APPDATA%\focusd` for `focusd.db.*.pre-v3`. Open candidates read-only in a SQLite tool, run `PRAGMA integrity_check;`, and look up the table definitions with `SELECT sql FROM sqlite_schema WHERE name IN ('apps_daily','sessions');`. A v1.0.x-compatible snapshot returns `ok`, has `UNIQUE(date, exe_name)` on `apps_daily`, and has no `app_id` column in `apps_daily` or `sessions`. Check that its history is the history you intend to restore. More than one verified snapshot can share the suffix.
3. Move the current `focusd.db` and any `focusd.db-wal` and `focusd.db-shm` files together to a separate folder. Copy the selected legacy snapshot into `%APPDATA%\focusd\focusd.db`. Keep the original snapshot and the moved files.
4. Install or launch the v1.0.x release. The restored database contains history through its snapshot date. The moved database preserves any history recorded after the upgrade.

---

## Commands

```
focusd                       Launch interactive TUI (default)
focusd start                 Start the background daemon
focusd stop                  Request graceful shutdown of the current daemon
focusd status        (s)     Daemon + tracking status with today's top 5 apps
focusd stats         (st)    Full daily breakdown: top apps + grouped browsing
focusd pause         (p)     Pause tracking (daemon keeps running, drops samples)
focusd resume        (r)     Resume tracking
focusd focus [min]           Start a Pomodoro timer (saved default, max 1440)
focusd stop-timer            Stop the running Pomodoro
focusd limit <app> <min>     Set a daily time limit (omit args to list)
focusd update                Check for and install updates
focusd help          (h)     Show built-in help
focusd version       (-v)    Print version
```

### Subcommands

```
focusd retention status      Show current retention window
focusd retention set <days>  Set retention (1–365, default 7)
focusd retention reset       Reset retention to default

focusd autostart status      Show autostart state
focusd autostart enable      Add daemon to HKCU\...\Run
focusd autostart disable     Remove daemon from HKCU\...\Run

focusd path status           Show whether install dir is on PATH
focusd path enable           Append install dir to user PATH
focusd path disable          Remove install dir from user PATH

focusd browser list          Show user-defined browsers
focusd browser add <exe>     Add a custom browser executable
focusd browser remove <exe>  Remove a custom browser

focusd privacy [status|set <titles|categories|strict>]
focusd idle [status|set <0..240>]
focusd track-while-idle [status|enable|disable]
focusd display [list|set <app-id> <label>|remove <app-id>]
focusd site [list|set <site-name> <label>|remove <site-name>]
```

PATH and autostart controls require an existing installation and do not overwrite its binaries. A portable pair uses the daemon beside the running CLI and shares the current user's data profile; one daemon can own a profile at a time.

---

## Architecture

```mermaid
flowchart LR
    client[CLI / TUI] <-->|Authenticated per-profile loopback| daemon[Daemon controller]
    daemon --> db[(Local SQLite history, clock and timer)]
    client -->|Read bounded history| db
    client --> config[Local preferences]
    daemon --> config
```

| Package | Purpose |
|---------|---------|
| `cmd/focusd` | Entry point for the CLI/TUI binary. Attaches the parent console and dispatches CLI/TUI commands. |
| `cmd/focusd_daemon` | Entry point for the silent daemon. Acquires profile ownership, initializes storage and starts the guarded tracker. |
| `cmd/release_notes` | Build-time helper that generates `release_notes.md` from `git log` via the GitHub Models API. |
| `cli` | Command parsing, interactive menu, update flow, status / stats / export commands. |
| `core` | Tracker loop, IPC client helpers, app classification, title cleaner, notifications (Windows Toast). |
| `coreapi` | Shared cross-package data: authenticated IPC, browser categories, timer state, exports and aggregation. |
| `storage` | SQLite schema and queries, retention enforcement, browser registry, durable config. |
| `system` | All Windows-specific code: Win32 syscalls (`user32`, `kernel32`, `psapi`), process enumeration, registry (autostart + PATH), user-config file, daemon process spawn. Windows is the supported build platform. |
| `tui` | Bubble Tea / Lipgloss model, splash, tabs, dashboard, stats, focus, limits, settings panels. |
| `ui` | ANSI colours, table renderer, duration formatter for the classic CLI commands. |

### IPC
The daemon publishes an ephemeral loopback endpoint in `%APPDATA%\focusd\ipc.endpoint.json`. Requests are authenticated with the private `ipc.key`, bound to the daemon generation, and limited to 4 KiB. Connection and controller queues are bounded.

| Command | Effect |
|---------|--------|
| `stop` | Flush safe tracking state and exit; a running timer remains available for offline completion. |
| `flush` | Persist completed and active intervals together without closing the current session or increasing its open count. |
| `reset` | Confirm a backup and reset through the single writer; return a durable operation receipt. |
| `timer-start` / `timer-stop` | Serialize timer changes with tracking and reset. |

The CLI calls `flush` before reading stats so reports never miss the in-flight session.

### Tickers inside the tracker loop
| Ticker | Interval | What it does |
|--------|----------|--------------|
| `pollTicker` | 5s (configurable) | Sample the foreground window |
| `batchTicker` | 5 min | Write batched sessions to SQLite |
| `persistTicker` | 5 min | Snapshot the active session for crash recovery |
| `retentionTicker` | 1 hour | Delete rows older than retention window |
| `focusTicker` | 5s | Pomodoro completion, break reminders, app-limit notifications |

---

## Data & Configuration

Everything lives under `%APPDATA%\focusd\`.

| File | Contents |
|------|----------|
| `focusd.db` | SQLite database (WAL mode, incremental autovacuum, NORMAL synchronous) |
| `config.json` | User config: whitelist, app limits, Pomodoro minutes, break reminder, snooze duration, custom browsers |
| `ipc.endpoint.json`, `ipc.key` | Per-profile daemon discovery and authentication |
| `daemon.lock`, `tui-clients/` | Writer ownership and bounded TUI presence leases |

### Database schema

```sql
config           (key, value, updated_at) -- clock, timer, generation and reset receipts
sessions         -- app/session identities, permitted metadata, safe interval and local date
apps_daily       -- daily per-install usage; UNIQUE(date, app_id)
browsing_daily   -- daily per-install site usage; UNIQUE(date, app_id, site_name)
active_session   -- singleton checkpoint; usage is bounded by last_seen
```

Schema version 4 adds safe site metadata, session identities and generation checks. Migrations back up existing databases; legacy identity buckets remain separate from new installs.

### Defaults & ranges (from `storage/config.go` and `system/userconfig.go`)

| Setting | Default | Range |
|---------|---------|-------|
| Retention (days) | 7 | 1 – 365 |
| Tracking poll interval (s) | 5 | 1 – 60 |
| Pomodoro (min) | 25 | 1 – 1440 |
| Break reminder (min) | 60 | > 0 |
| Snooze (min) | 60 | > 0 |

### Registry keys written

- `HKCU\Software\Microsoft\Windows\CurrentVersion\Run\focusd` — autostart entry (full quoted path to `focusd_daemon.exe`).
- `HKCU\Environment\Path` — append-only modification of user PATH.
- `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\Focusd` — written by the NSIS installer for **Add/Remove Programs**.

---

## Privacy

Privacy mode is available in Settings and `focusd privacy`. `titles` keeps window titles, `categories` keeps only recognized public site categories, and `strict` stores no browser titles or site categories. Existing title-redaction preferences stay strict until explicitly changed. New private/Tor activity keeps generic browser app time with `[redacted]` metadata and no site row. Private-window suffix detection is best effort; choose strict mode to prevent unknown browser titles from being stored. Changing modes does not erase old history.

focusd is built for privacy by design:

- **No telemetry.** `focusd update` checks GitHub for the latest release. If you confirm an update, it downloads the release checksum manifest and installer.
- **Local-only storage.** All data lives in `%APPDATA%\focusd\focusd.db`. The SQLite file is standard; query it with any SQL tool.
- **Titles, not URLs.** Browser tracking records the window title only. There is no browser extension, no HTTP interception, no DNS sniffing.
- **Whitelist & pause** give you full control. Whitelisted executables are never recorded.
- **No privilege escalation.** Both binaries, the installer, and the auto-updater run entirely under your user account; nothing in focusd requests elevation. The install directory, the autostart entry, and the user PATH all live under `%APPDATA%` or HKCU.
- **Open source.** Full source code available. Audit it yourself.

---

## Building from Source

**Requirements.** Windows and Go **1.26.11 or newer**. The release workflow uses **Go 1.27.5**, specified by the `toolchain` directive in `go.mod`. Install NSIS and add `makensis` to `PATH` to build the installer.

Run `.\tests\windows-sandbox\run.ps1` from PowerShell on a host with Windows Sandbox enabled. It builds the current checkout, then checks startup choices, verified silent upgrades, notifications, and registry cleanup in a disposable guest.

```powershell
git clone https://github.com/0xarchit/focusd.git
cd focusd

# Build the CLI, background daemon, and installer.
.\scripts\build-windows.ps1 -Installer
```

Run the script without `-Installer` to build the two executables only. Pass `-Version X.Y.Z` to set the application and Windows file versions for a release build.

### CI

| Workflow | Trigger | Output |
|----------|---------|--------|
| `.github/workflows/release.yml` | Push of a `vX.Y.Z` tag | Publishes the installer EXE, portable ZIP, SHA-256 checksums, GitHub build provenance, and release notes. |
| `.github/workflows/test_build.yml` | Push to `test` or manual dispatch | Builds an unsigned test installer and uploads it as a 5-day artifact. |
| `.github/workflows/deploy-site.yml` | Push to `main`/`master` changing `website/**` or the workflow, or manual dispatch | Deploys the static site to GitHub Pages (`focusd.0xarchit.is-a.dev`). |

---

## Uninstalling

Use **Settings → Apps → Installed apps → Focusd → Uninstall**, which invokes the NSIS uninstaller. It stops the daemon, removes the binaries and completed update downloads, deletes the autostart registry entry, and removes the install directory from your user `PATH`.

To delete your usage history as well, remove `%APPDATA%\focusd\` manually after uninstalling.

---

## Contributing

Contributions welcome. See [CONTRIBUTING.md](.github/CONTRIBUTING.md) and [CODE_OF_CONDUCT.md](.github/CODE_OF_CONDUCT.md). Security issues: see [SECURITY.md](.github/SECURITY.md).

## License

MIT License — see [LICENSE](LICENSE).

---

<p align="center">
  <sub>Built by <a href="https://github.com/0xarchit">@0xarchit</a></sub>
</p>
