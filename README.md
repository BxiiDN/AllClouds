<p align="center"><img src="assets/logo-256.png" width="96" alt="AllCloud"></p>

# AllCloud

AllCloud menjadikan akun **Google Drive** dan **TeraBox** sebagai **Cloud SSD**: drive Windows (misalnya `X:`) yang bisa dipakai untuk menyimpan file, memasang aplikasi, dan memasang game dari Steam, Epic, EA, Ubisoft, Battle.net, Rockstar dan GOG. Game tetap berjalan di CPU dan GPU komputer sendiri; AllCloud hanya mengalirkan file-nya dari cloud.

Gratis selamanya, open source (MIT), tanpa iklan, tanpa langganan, tanpa akun AllCloud.

> Status: pra-rilis (0.1). Lihat [status fitur](#status-fitur) dan [hasil pengujian](docs/TEST-RESULTS.md) sebelum memakainya untuk data penting.

<p align="center">
<img src="https://raw.githubusercontent.com/BxiiDN/AllClouds/screenshots/Light-dashboard.png" width="49%" alt="Dashboard">
<img src="https://raw.githubusercontent.com/BxiiDN/AllClouds/screenshots/Dark-drives.png" width="49%" alt="Drives (dark)">
</p>
<p align="center"><sub>Screenshot diambil otomatis oleh CI dari build terbaru, di Windows dengan WinFsp.</sub></p>

## Cara kerja singkat

```
Aplikasi / launcher game
        │  (Win32 file API)
   WinFsp (driver, drive X:)
        │
AllCloud.exe — engine Go dimuat di dalam proses aplikasi
  ├─ blockfs   : file dipecah menjadi blok, dedup SHA-256, CRC-32C per 256 KiB,
  │              buffer RAM + write-back, journal metadata, prefetch prediktif
  ├─ rclone    : backend Google Drive (OAuth resmi), pacer/rate limit, RC API lokal
  └─ terabox   : backend rclone khusus untuk TeraBox (sesi akun pengguna sendiri)
        │
Google Drive / TeraBox (beberapa akun digabung)
```

* **Tanpa cache lokal.** Data file tidak pernah ditulis ke C: atau disk fisik lain. Satu-satunya buffer adalah RAM (batas diatur per mode). Yang disimpan lokal hanya program, konfigurasi, sesi login terenkripsi (DPAPI), journal metadata kecil dan log. Lihat [catatan penyimpanan lokal](docs/ARCHITECTURE.md#penyimpanan-lokal).
* **Gabung banyak akun.** Satu drive bisa memakai beberapa akun sekaligus; blok baru ditempatkan di akun dengan ruang kosong terbanyak. Kapasitas yang ditampilkan Windows adalah kapasitas cloud yang sebenarnya.
* **File lama di akun tetap terlihat.** Folder `X:\Cloud Files\<nama akun>\` menampilkan isi asli setiap akun (file yang diunggah lewat situs atau aplikasi lain). File itu bisa dibuka, disalin, diganti nama, dihapus dan ditambah; perubahan langsung terjadi di akun cloud. Data AllCloud sendiri (folder `AllCloud`) disembunyikan dari tampilan ini.
* **Aman terhadap crash.** Metadata hanya menunjuk blok yang sudah selesai diunggah dan terverifikasi; journal yang terpotong diabaikan saat pemulihan; snapshot metadata juga disimpan di cloud.

## Instalasi

1. Unduh `AllCloud-Setup.exe` dari [Releases](https://github.com/BxiiDN/AllClouds/releases).
2. Jalankan. Installer memasang WinFsp (bila belum ada) dan **AllCloud.exe** — satu file, engine ada di dalamnya. AllCloud berjalan di tray saat Windows menyala dan me-mount drive.
3. Buka AllCloud → **Cloud accounts** → *Add Google Drive* / *Add TeraBox*, lalu **Drives** → *Create and mount*.

`AllCloud-Portable.zip` berisi AllCloud.exe yang sama untuk dipakai tanpa instalasi (WinFsp harus sudah terpasang).

Catatan: drive milik sesi pengguna yang menjalankan AllCloud. Program yang dijalankan "as administrator" dan layanan latar belakang (misalnya layanan EA app) mungkin tidak melihat drive.

### Login

* **Google Drive**: halaman persetujuan Google terbuka di browser; AllCloud meminta izin akses Google Drive penuh (`drive`) agar file lama di akun bisa tampil di `Cloud Files`. Akun yang ditambahkan dengan versi 0.1.3 atau lebih lama hanya punya izin `drive.file`: klik **Sign in again** di halaman Cloud accounts.
* **TeraBox**: halaman login resmi TeraBox terbuka di jendela aplikasi (WebView2 mode InPrivate). CAPTCHA/verifikasi diselesaikan oleh pengguna sendiri; AllCloud tidak pernah melewatinya. Setelah login, cookie sesi dienkripsi dan profil browser sementara dihapus.

## Status fitur

Legenda: **Teruji** = diuji otomatis di CI (Windows asli + WinFsp asli) · **Dibangun** = kode lengkap, dikompilasi, belum diuji dengan akun/aplikasi nyata · **Tidak didukung**.

| Area | Status |
|---|---|
| Mount WinFsp, huruf drive, auto-mount, unmount aman, restart engine | Teruji |
| Read/write/rename/move/copy/delete, akses acak, I/O paralel | Teruji |
| File locking (byte-range + share mode), memory-mapped file | Teruji |
| Menjalankan `.exe` + DLL dari drive (toolchain Go dijalankan dari drive) | Teruji |
| Dedup, blok nol (sparse), packing file kecil, CRC, crash recovery, pemulihan metadata dari cloud | Teruji (unit test + integrasi) |
| `Cloud Files`: file lama di akun tampil dan bisa dibaca, disalin masuk, diganti nama, dihapus | Teruji (dengan akun cloud pengganti lokal) |
| Audit Process Monitor: engine tidak menulis data ke luar folder yang diizinkan | Teruji (dengan akun cloud pengganti lokal) |
| Google Drive (OAuth, multi-akun, refresh token) | Dibangun – menunggu uji dengan akun nyata |
| TeraBox (backend kustom) | Dibangun – menunggu uji dengan akun nyata |
| Integrasi Steam (library di drive, play, verify) / Epic / GOG / launcher lain | Dibangun – menunggu uji dengan launcher nyata |
| Anti-cheat kernel (EAC, BattlEye, Vanguard) | Belum diuji; sebagian anti-cheat bisa menolak volume non-NTFS asli |
| Xbox app / Microsoft Store | Tidak didukung (butuh NTFS asli + Gaming Services) |

Detail jujur tentang hasil uji ada di [docs/TEST-RESULTS.md](docs/TEST-RESULTS.md).

## Membangun dari sumber

Semua build berjalan di GitHub Actions (`.github/workflows/ci.yml`). Secara lokal:

```
cd engine && go test ./internal/... && go build ./cmd/allcloud-engine     # Go 1.26
dotnet publish app/AllCloud/AllCloud.csproj -c Release -r win-x64       # .NET 10
iscc installer/AllCloud.iss                                              # Inno Setup 6
```

Dokumentasi teknis: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Lisensi

MIT. Komponen pihak ketiga: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
