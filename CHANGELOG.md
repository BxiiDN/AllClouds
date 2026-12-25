# Changelog

## 0.1.5 – 2026-12-25

- Fixed: downloads and other writes to a drive hung forever ("Connecting…" in download managers) when the cloud account refused uploads. After 60 s of refusals (HTTP 401/403, expired sign-in) new writes and flushes now fail with an error instead of waiting; data already written stays in RAM and is uploaded as soon as the account accepts again. The drive card shows the reason. Network outages are still waited out without limit.
- TeraBox: upload servers are now looked up the way the official clients do (`<region>-data.terabox.com`, then fallbacks); a server that refuses an upload (HTTP 403, wrong region) is skipped and the next one is tried. Precreate sends `file_limit_switch_v34` like the web client.
- Security: TeraBox errors no longer include URL query strings, which carried the session's `jsToken` into the log. Errors now name the endpoint (host and path) instead.
- Fixed: Google accounts failed with `unauthorized_client` after "Sign in again" when a custom OAuth client had been stored before. The account now stores exactly the client that issued the token, and accounts already in that state are repaired automatically when they connect. A failed re-sign-in restores the previous credentials.

## 0.1.4 – 2026-12-23

- New: `X:\Cloud Files\<account>\` shows the files that are already in each cloud account (uploaded with the provider's website or other apps). They can be opened, copied, renamed, moved within the account, deleted and added; changes go straight to the account. Reads stream through a RAM-only cache, uploads stream directly to the cloud: nothing is written to local disks. AllCloud's own data folder stays hidden there.
- Google Drive sign-in now asks for full Drive access (`drive` scope) so existing files can be shown. Accounts added with 0.1.3 or older keep the limited `drive.file` access until "Sign in again" is clicked on the Cloud accounts page; the page shows a hint for those accounts. TeraBox accounts show their existing files right away.
- New: "Sign in again" button per account (Google and TeraBox) that keeps the account and its data.

## 0.1.3 – 2026-12-13

- Fixed: Google Drive accounts went offline about an hour after start ("couldn't fetch token ... context canceled"). The connection kept a context that was cancelled right after connecting, so OAuth token refreshes failed. Accounts that go offline are now also reconnected with a fresh connection instead of retrying the broken one.
- No more time limits during connection loss: reads wait until the cloud is reachable again instead of failing after ~16 s, and uploads retry until they succeed (also on other accounts of the drive). Only a full cloud or data that fails its checksum six times returns an error.

## 0.1.2 – 2026-12-13

- Fixed: drive capacity used the "free" value of the TeraBox quota API, which is not the remaining space. Free space is now total minus used for every provider, matching the Cloud accounts page and File Explorer.

## 0.1.1 – 2026-12-13

- Drive cards show how much space AllCloud data uses and how much is taken by other files already in the cloud accounts (the free space Windows shows is the real free space of the accounts).
- The account list in "New drive" shows capacity once it is known.

## 0.1.0 – 2026-12-13

First public pre-release.

### Engine
- `blockfs`: cloud-only block file system. Fixed-size blocks (1–16 MiB per drive), SHA-256 deduplication (also between concurrent uploads), all-zero blocks stored as holes, small blocks packed into shared objects, CRC-32C per 256 KiB piece verified on every read, RAM-only read cache and write-back buffer with back-pressure, adaptive read-ahead, predictive start-up prefetch per game folder, metadata journal with torn-write recovery, metadata snapshots replicated to the cloud, delayed garbage collection, orphan cleanup, multi-account placement by free space with failover.
- WinFsp mount through cgofuse: case-insensitive/case-preserving names, Windows attributes and creation time, readdir-plus, NTFS file system name, Windows cache manager enabled.
- rclone v1.76.1 as a library: Google Drive backend (scope `drive.file`), credentials stored through a DPAPI-encrypted rclone config storage, local authenticated remote control API with `allcloud/*` methods.
- New rclone backend `terabox` (session of the user's own account).
- Engine built as `allcloud_engine.dll` and loaded by AllCloud.exe: one file, one process. Safe unmount on exit, sign-out and shutdown.

### App
- Fixed: the app closed when switching to Drives and other pages while no account or drive existed (empty lists arrived as null). Unexpected errors are now logged to `logs\app.log` instead of closing the app.
- WPF (.NET 10) with the Windows 11 Fluent theme, light/dark/system.
- Dashboard (capacity, speed chart, latency, connection), accounts, drives, game library (Steam/Epic/GOG detection, Steam library registration, warm-up, play, verify), performance modes (Gaming, Balanced, Low memory, custom), settings, tray icon, start with Windows, update from GitHub Releases with SHA-256 verification.

### Distribution
- `AllCloud-Setup.exe` (Inno Setup, bundles WinFsp), `AllCloud-Portable.zip`, `SHA256SUMS.txt`, CI with unit tests, WinFsp integration test and installer test.
