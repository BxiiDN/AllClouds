# AllCloud architecture

## Components

| Path | Language | Role |
|---|---|---|
| `engine/internal/blockfs` | Go | Cloud SSD file system: blocks, metadata journal, RAM cache, write-back, prefetch, GC |
| `engine/internal/fusefs` | Go | WinFsp/FUSE adapter (cgofuse, no C compiler needed on Windows) |
| `engine/internal/rstore` | Go | `blockfs.Store` on top of any rclone `fs.Fs`; in-memory object handle index; bandwidth limits |
| `engine/backend/terabox` | Go | rclone backend for TeraBox |
| `engine/internal/core` | Go | accounts, drives, mounts, reconnect supervision, `allcloud/*` rc methods, DPAPI config storage |
| `engine/internal/secret` | Go | DPAPI (`CryptProtectData`) wrapper |
| `engine/internal/host` | Go | starts/stops the engine inside a process, Google sign-in |
| `engine/cmd/allcloud-dll` | Go | `allcloud_engine.dll` (c-shared) loaded by AllCloud.exe |
| `engine/cmd/allcloud-engine` | Go | headless engine used only by the automated tests |
| `app/AllCloud` | C# / WPF | desktop app; hosts the engine in its own process; published as a single `AllCloud.exe` |
| `installer` | Inno Setup | installer, bundles WinFsp |
| `tests/fsprobe`, `tests/integration` | Go / PowerShell | real WinFsp integration test |

## Why rclone is used as a library

rclone's VFS layer (`vfs-cache-mode`) keeps file data in a local cache directory for any random write. That conflicts with the "no local cache" requirement, and pointing the cache at the mounted drive itself would recurse. AllCloud therefore replaces the VFS layer with its own block file system and uses rclone for what it does well: provider backends, OAuth, request pacing and retries, and the remote control server. rclone's source is not forked; it is imported at a pinned version, which keeps upstream security fixes easy to take.

## One process

AllCloud.exe loads the Go engine (`allcloud_engine.dll`, bundled inside the single-file executable) into its own process. The drives are mounted while AllCloud runs; it starts with Windows (tray) and closing the window keeps it in the notification area. Exit from the tray, sign-out and shutdown unmount every drive safely after uploading pending data.

Consequence of the one-process design: drive letters belong to the signed-in user's session. Programs started "as administrator" and Windows services (for example the EA app's background service) may not see the drive.

## Data layout in the cloud

Every account gets a folder `AllCloud/allcloud/<driveId>/`:

```
o/<xx>/<128-bit random id>     data objects (one block, or several packed small blocks)
meta/snap-<seq>-<time>.json.gz metadata snapshots (newest 3 kept, on up to 2 accounts)
```

A file is a list of block references `{object, offset, length, valid, sha256, crc32c[]}`. Block size is fixed per drive. Holes (never written or all-zero) have no object.

## Write path

1. `Write` copies data into a RAM block buffer (read-modify-write fetches the old block first if the write is partial).
2. RAM used by unsent data is bounded (`dirtyBytes`); writers wait when the limit is reached instead of spilling to disk.
3. The flusher uploads blocks that are idle for `writeBackDelay`, on `Flush`/close, or immediately under memory pressure. `fsync` waits for the upload.
4. Upload: zero check → SHA-256 dedup (also against uploads in flight) → pack (< 1 MiB) or single object → retry with back-off, failing over to another account.
5. Only after the object is stored, the block reference is committed to the journal. A crash therefore never leaves a reference to missing data.

## Read path

`Read` serves from the dirty buffer, else from the RAM piece cache, else downloads the missing 256 KiB pieces with one ranged request per contiguous run and verifies each piece's CRC-32C. Concurrent requests for the same piece are merged. Sequential access doubles the read-ahead window up to `readAheadMax`; random access uses single pieces (dynamic request size).

**Predictive prefetch**: the first demand read of every piece inside an application folder (`steamapps/common/<game>` or the first two path levels) is recorded in order. The next time a file in that folder is opened, the trace is replayed in the background within 60 % of the read cache.

## Cloud Files (existing account files)

`X:\Cloud Files\<account label>\` is a passthrough view of each account's real contents (package `engine/internal/cloudfiles`). It is routed in `fusefs` before blockfs, so the block file system and its data are untouched by it.

* Directory listings come from rclone (`List`) and are kept in RAM for 20 s; AllCloud's own folder (`AllCloud` at the account root) is hidden.
* Reads use ranged GETs into a RAM-only piece cache (1 MiB pieces, 192 MiB total, read-ahead up to 16 MiB). Network errors are retried without limit, as in blockfs.
* New files are streamed straight to the provider (`Put` with unknown size) while Windows writes them; out-of-order writes wait in a RAM reorder buffer (max. 96 MiB). In-place edits of an existing file up to 512 MiB are done in RAM and uploaded when the file is closed. Nothing is spooled to a local disk.
* Rename/move inside one account use the provider's server-side move; moves between accounts or into the AllCloud part of the drive return `EXDEV`, so Explorer copies and deletes instead.
* Google accounts need the full `drive` scope. Accounts authorised with `drive.file` (0.1.3 and older) only see AllCloud's own files until they are signed in again (`allcloud/account/reauth`).

## Metadata journal and recovery

`journal.wal` (JSON lines) + `snapshot.json.gz` in the local metadata directory. Torn trailing records are ignored on replay. Snapshots rotate the WAL atomically. Every 60 s a snapshot is also uploaded to the cloud; if local metadata is missing at mount time, the newest cloud snapshot is used. Garbage objects are deleted only after 10 minutes *and* after a newer cloud snapshot exists.

## Security

* rc API: `127.0.0.1` only, HTTP basic auth with a random password generated at every start. The engine runs inside AllCloud.exe; `ui/rc.json` (readable only by the user) exists for diagnostics.
* Credentials: rclone config sections live in memory and are saved per account as DPAPI-encrypted files (`secrets/acct_<id>.bin`). Refreshed OAuth tokens are re-encrypted automatically. Errors are redacted before logging.
* Accounts are isolated: each has its own rclone remote and credentials file; a drive only reads objects whose account is recorded in its metadata.

## Penyimpanan lokal

Ditulis ke disk lokal oleh AllCloud:

| Lokasi | Isi | Ukuran tipikal |
|---|---|---|
| `C:\Program Files\AllCloud\AllCloud.exe` | program (satu file) | ~100 MB |
| `%TEMP%\.net\AllCloud` | isi program yang dibuka dari AllCloud.exe saat pertama kali jalan | ~200 MB |
| `%LOCALAPPDATA%\AllCloud\config.json` | daftar akun/drive, pengaturan | < 10 KB |
| `%LOCALAPPDATA%\AllCloud\secrets` | sesi login terenkripsi DPAPI | < 10 KB |
| `%LOCALAPPDATA%\AllCloud\meta\<drive>` | journal metadata (nama, ukuran, referensi blok) | ~1–3 MB per 100 GB data |
| `%LOCALAPPDATA%\AllCloud\logs` | log engine (maks 4 × 5 MB) dan app.log | < 25 MB |
| `%LOCALAPPDATA%\AllCloud\app.json` | preferensi aplikasi | < 5 KB |

Tidak ditulis oleh AllCloud, tetapi dapat terjadi di Windows dan perlu diketahui:

* **pagefile.sys** — Windows dapat memindahkan halaman RAM (termasuk buffer AllCloud) ke pagefile saat RAM penuh. AllCloud tidak bisa mencegahnya tanpa mengunci memori.
* **Shader cache driver GPU** (`%LOCALAPPDATA%\NVIDIA\DXCache`, `D3DSCache`) — ditulis oleh driver, bukan game. Shader cache Steam berada di folder library Steam, jadi di drive AllCloud.
* **Cache launcher** (mis. folder download sementara launcher) — tergantung launcher; Steam menaruh `downloading/` dan `temp/` di dalam library (di drive AllCloud).
* **Cache sistem file Windows** — dengan `FileInfoTimeout=-1`, Windows Cache Manager menyimpan data file di RAM (standby list), bukan di disk.
