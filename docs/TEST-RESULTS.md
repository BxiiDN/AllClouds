# Test results

This page lists what has been tested, how, and what has **not** been tested yet. Nothing here is estimated: every number comes from a CI run whose log is public (GitHub Actions → workflow "CI").

## How AllCloud is tested

| Suite | Where | What |
|---|---|---|
| `engine/internal/cloudfiles` unit tests (Go race detector) | Linux + Windows runners | existing account files listed and read (AllCloud folder hidden, case-insensitive names), new file written out of order and streamed to the account, in-place edit, rename, delete, cross-account move refused with EXDEV |
| `engine/internal/blockfs` unit tests (17 tests, Go race detector) | Linux + Windows runners | random I/O against an in-memory model, truncate/grow, deduplication, zero blocks, small-file packing, crash recovery, metadata recovery from the cloud, checksum corruption detection, account failover, bounded RAM, no file data on local disk, predictive prefetch, concurrent namespace stress |
| `tests/integration/mount-test.ps1` | Windows Server runner, real WinFsp 2.2 driver | production engine binary, mounted as `X:`; two local folders stand in for two cloud accounts (CI has no Google/TeraBox credentials) |
| `fsprobe` (part of the integration test) | same | real Win32 I/O: sequential and random I/O, 2 000 small files, 16 concurrent readers, rename/move/copy/delete, case-insensitive names, byte-range locks (`LockFileEx`), share modes, memory-mapped file, running an `.exe` from the drive, free space |
| Process Monitor audit | same | Sysinternals Process Monitor records every write of `allcloud-engine.exe` while the probe runs and during safe unmount |
| Installer test | Windows runner | silent install of `AllCloud-Setup.exe`, WinFsp installed, AllCloud.exe starts with its built-in engine answering on the authenticated API (exactly one AllCloud process), silent uninstall removes the files |
| Page self-test | Windows runner | first start with no accounts or drives: every page is opened twice while status updates arrive; the app must keep running and log no error |

## Latest results (CI runs 48992825102 and 49025873433, 12–13 Dec 2026, Windows Server, WinFsp 2.2)

| Check | Result |
|---|---|
| Engine start and auto-mount | pass (1.2 s) |
| rc API rejects requests without credentials | pass (HTTP 401) |
| Volume reported to Windows | pass, file system `NTFS`, capacity of the accounts |
| Sequential write 256 MiB incl. upload + `FlushFileBuffers` | pass, 134–235 MB/s* |
| Sequential read 256 MiB | pass, 427–893 MB/s* |
| 600 random writes into a preallocated 64 MiB file with interleaved verified reads | pass, 0.6 s |
| 2 000 small files | pass, 2.0 s |
| 16 concurrent readers, rename/move/copy/delete, case-insensitive open | pass |
| Byte-range locks and exclusive share mode | pass |
| Memory-mapped file write + read back | pass |
| Run an `.exe` stored on the drive | pass |
| Safe unmount → remount → all SHA-256 hashes match | pass |
| Copy a Go toolchain (14 986 files) onto the drive | pass, 18 s |
| Run `go build` with compiler, linker and cache **on the drive**, run the result | pass |
| Engine shutdown → new engine process → hashes match, exe still runs | pass |
| Local disk audit: engine data directory vs. data stored | 1.7 MiB (config, metadata journal, logs) for 653 MiB of file data |
| Cloud Files: an existing 12 MiB file in the stand-in account is listed and read through `X:\Cloud Files\Test account 1` (run 51327229542) | pass, SHA-256 matches; `AllCloud` folder hidden |
| Cloud Files: copy 80 MiB in, rename, delete (run 51327229542) | pass, upload committed 2.5 s after the copy, hash matches in the account |
| Process Monitor: engine writes outside stand-in cloud / metadata folders | **none** (228 write operations, all allowed; NTFS `$LogFile`/`$Mft` journaling and the harness's stderr capture are excluded) |
| Installer, built-in engine (one AllCloud process), uninstall | pass |
| Page self-test, first start without accounts or drives | pass (every page opened twice, no error, app kept running) |

\* Throughput with local folders as stand-in accounts measures the engine and WinFsp, not your Internet connection. With real cloud accounts the speed is bounded by bandwidth, latency and provider limits.

## Not tested yet (requires the owner's accounts or hardware)

| Item | Why it is open |
|---|---|
| Google Drive with a real account (OAuth sign-in, token refresh, quota, upload/download) | needs an interactive Google sign-in |
| TeraBox with a real account | needs an interactive TeraBox sign-in; the backend uses unofficial web endpoints that can change |
| Multi-account with real providers | as above |
| Steam / Epic / EA / Ubisoft / Battle.net / Rockstar / GOG: install, update, DLC, verify, play | needs the launchers, accounts and games |
| Anti-cheat (EAC, BattlEye, Vanguard, …) | not tested; kernel anti-cheat may refuse a non-native volume |
| FPS stability and stutter on the ASUS TUF Gaming A15 FA507RC (Ryzen 7 6800H, RTX 3050, 8 GB) | needs the laptop |
| Behaviour when the Internet connection drops during a game | engine level: unit test simulates an outage longer than the old retry budget; reads and fsync wait and then succeed. Not yet tested during a real game |

These rows will be updated as real-account testing is done.
