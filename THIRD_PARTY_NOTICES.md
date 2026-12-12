# Third-party software

| Component | Use in AllCloud | License |
|---|---|---|
| [rclone](https://github.com/rclone/rclone) v1.76.1 | Go library: Google Drive backend, OAuth, remote control API, logging, pacing/retry | MIT |
| [WinFsp](https://github.com/winfsp/winfsp) v2.2 | File system driver; the unmodified MSI installer is bundled with AllCloud-Setup.exe | GPLv3 with FLOSS exception (AllCloud is MIT, an eligible FLOSS license). Source: https://github.com/winfsp/winfsp |
| [cgofuse](https://github.com/winfsp/cgofuse) | Go binding to WinFsp-FUSE | MIT |
| golang.org/x/sys, golang.org/x/time | Windows service, rate limiting | BSD-3-Clause |
| Microsoft.Web.WebView2 | TeraBox sign-in window | Microsoft WebView2 SDK license (redistributable) |
| .NET runtime / WPF | Desktop app (self-contained) | MIT |

All other transitive Go modules are listed in `engine/go.sum`; their licenses are those of the rclone dependency set (MIT, BSD, Apache-2.0).

The TeraBox backend (`engine/backend/terabox`) is original code written for AllCloud. Its knowledge of the TeraBox web endpoints comes from observing the official web client and public documentation of open-source projects; no third-party code was copied.
