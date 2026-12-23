<#
  Real WinFsp integration test of the AllCloud engine.

  Two local folders stand in for two cloud accounts (the CI runner has no
  Google/TeraBox credentials). Everything else is the production code path:
  blockfs + WinFsp mount + rc API + safe unmount + restart recovery.

  The test also audits local disk usage: file data must only appear in the
  stand-in cloud folders, never in the engine's data directory, TEMP, or
  anywhere else on C:. Process Monitor records the engine's file writes.
#>
param(
  [Parameter(Mandatory)] [string] $Engine,
  [Parameter(Mandatory)] [string] $Probe,
  [Parameter(Mandatory)] [string] $Work,
  [string] $Letter = 'X',
  [switch] $Procmon
)
$ErrorActionPreference = 'Stop'
$report = [ordered]@{ started = (Get-Date).ToString('s'); steps = @() }
function Step($name, [scriptblock]$body) {
  $sw = [Diagnostics.Stopwatch]::StartNew()
  try {
    $detail = & $body
    $report.steps += [ordered]@{ name = $name; ok = $true; seconds = [math]::Round($sw.Elapsed.TotalSeconds, 2); detail = "$detail" }
    Add-Content (Join-Path $Work 'progress.log') "PASS $name $detail"
    Write-Host "[PASS] $name ($([math]::Round($sw.Elapsed.TotalSeconds,1))s) $detail"
  } catch {
    $report.steps += [ordered]@{ name = $name; ok = $false; seconds = [math]::Round($sw.Elapsed.TotalSeconds, 2); detail = "$_" }
    Add-Content (Join-Path $Work 'progress.log') "FAIL $name $_"
    Write-Host "[FAIL] $name : $_"
    $script:failed = $true
  }
}
$failed = $false
$data = Join-Path $Work 'data'
$c1 = Join-Path $Work 'cloud1'
$c2 = Join-Path $Work 'cloud2'
$r1 = Join-Path $Work 'account1-root'   # stands in for the whole account (files uploaded elsewhere)
New-Item -ItemType Directory -Force $data, $c1, $c2, (Join-Path $r1 'Photos'), (Join-Path $r1 'AllCloud') | Out-Null
$existing = New-Object byte[] (12MB); (New-Object Random 7).NextBytes($existing)
[IO.File]::WriteAllBytes((Join-Path $r1 'Photos\Beach.jpg'), $existing)
Set-Content (Join-Path $r1 'readme.txt') 'uploaded with the provider website'
function Hash($p) { (Get-FileHash $p -Algorithm SHA256).Hash }

$config = @{
  version = 1
  accounts = @(
    @{ id = 't1'; provider = 'test'; label = 'Test account 1'; added = 1 },
    @{ id = 't2'; provider = 'test'; label = 'Test account 2'; added = 2 })
  drives = @(@{ id = 'citest01'; name = 'AllCloud CI'; letter = $Letter; accounts = @('t1', 't2'); blockSize = 4194304; autoMount = $true; created = 1 })
  settings = @{ mode = 'balanced' }
}
$config | ConvertTo-Json -Depth 5 | Set-Content -Encoding utf8 (Join-Path $data 'config.json')

function Start-Engine {
  $engineArgs = @('run', '--data', "`"$data`"", '--addr', '127.0.0.1:47500', '--test-store', "`"t1=$c1`"", '--test-store', "`"t2=$c2`"", '--test-cloud-files', "`"t1=$r1`"")
  $p = Start-Process -FilePath $Engine -ArgumentList $engineArgs -PassThru -WindowStyle Hidden `
       -RedirectStandardError (Join-Path $Work "engine-stderr-$(Get-Random).txt")
  $deadline = (Get-Date).AddSeconds(120)
  while (-not (Test-Path "$($Letter):\")) {
    if ((Get-Date) -gt $deadline) { throw "drive $($Letter): did not appear" }
    if ($p.HasExited) { throw "engine exited with code $($p.ExitCode)" }
    Start-Sleep -Milliseconds 500
  }
  return $p
}
function Rc($method, $body = @{}) {
  $info = Get-Content (Join-Path $data 'ui\rc.json') | ConvertFrom-Json
  $pair = "$($info.user):$($info.pass)"
  $auth = 'Basic ' + [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($pair))
  Invoke-RestMethod -Method Post -Uri ($info.url.TrimEnd('/') + '/' + $method) -Headers @{ Authorization = $auth } `
    -ContentType 'application/json' -Body ($body | ConvertTo-Json -Depth 5)
}
function Run-Probe($mode, $out) {
  $p = Start-Process -FilePath $Probe -ArgumentList @($mode, "$($Letter):\probe") -PassThru -NoNewWindow `
       -RedirectStandardOutput (Join-Path $Work $out) -RedirectStandardError (Join-Path $Work "$out.stderr.txt")
  if (-not $p.WaitForExit(900000)) { $p.Kill(); throw "fsprobe $mode timed out; see $out.stderr.txt" }
  if ($p.ExitCode -ne 0) { throw "fsprobe $mode failed: $((Get-Content (Join-Path $Work "$out.stderr.txt") | Select-String FAIL) -join '; ')" }
}
function Wait-Gone { $d = (Get-Date).AddSeconds(300); while (Test-Path "$($Letter):\") { if ((Get-Date) -gt $d) { throw 'drive did not go away' }; Start-Sleep 1 } }

$pm = $null
if ($Procmon) {
  $pmDir = Join-Path $Work 'procmon'
  New-Item -ItemType Directory -Force $pmDir | Out-Null
  Invoke-WebRequest 'https://download.sysinternals.com/files/ProcessMonitor.zip' -OutFile "$pmDir\pm.zip"
  Expand-Archive "$pmDir\pm.zip" $pmDir -Force
  $pm = Join-Path $pmDir 'Procmon64.exe'
  & $pm /AcceptEula /Quiet /Minimized /BackingFile "$pmDir\trace.pml"
  Start-Sleep 5
}

$proc = $null
Step 'engine start + auto-mount' { $script:proc = Start-Engine; (Get-PSDrive $Letter).Root }
Step 'rc API requires authentication' {
  $code = 0
  try { Invoke-WebRequest -Method Post -Uri 'http://127.0.0.1:47500/allcloud/status' -ContentType 'application/json' -Body '{}' -UseBasicParsing | Out-Null; $code = 200 }
  catch { $code = [int]$_.Exception.Response.StatusCode }
  if ($code -ne 401) { throw "expected HTTP 401 without credentials, got $code" }
  'HTTP 401 without credentials'
}
Step 'volume reported to Windows' {
  $v = Get-Volume -DriveLetter $Letter -ErrorAction SilentlyContinue
  $fsName = (Get-CimInstance Win32_LogicalDisk -Filter "DeviceID='$($Letter):'").FileSystem
  "file system=$fsName label=$($v.FileSystemLabel) size=$([math]::Round($v.Size/1GB,1))GB"
}
Step 'fsprobe write (random I/O, locks, mmap, exe)' {
  Run-Probe write 'probe-write.json'
  'all probe checks passed'
}
Step 'Cloud Files: existing account files are visible and readable' {
  $root = "$($Letter):\Cloud Files"
  $deadline = (Get-Date).AddSeconds(30)
  while (-not (Test-Path "$root\Test account 1\readme.txt")) { if ((Get-Date) -gt $deadline) { throw "existing files not shown: $(Get-ChildItem $root -Recurse -ErrorAction SilentlyContinue | ForEach-Object FullName)" }; Start-Sleep 1 }
  $names = (Get-ChildItem $root).Name -join ', '
  if (Test-Path "$root\Test account 1\AllCloud") { throw 'internal AllCloud folder is visible' }
  if ((Hash "$root\test account 1\photos\beach.jpg") -ne (Hash (Join-Path $r1 'Photos\Beach.jpg'))) { throw 'content differs' }
  "accounts: $names; 12 MiB existing file read with matching SHA-256 (case-insensitive path)"
}
Step 'Cloud Files: copy in, rename, delete' {
  $root = "$($Letter):\Cloud Files\Test account 1"
  $src = Join-Path $Work 'upload.bin'
  $b = New-Object byte[] (80MB); (New-Object Random 9).NextBytes($b); [IO.File]::WriteAllBytes($src, $b)
  New-Item -ItemType Directory "$root\Uploads" | Out-Null
  $sw = [Diagnostics.Stopwatch]::StartNew()
  Copy-Item $src "$root\Uploads\upload.bin"
  $copied = $sw.Elapsed.TotalSeconds
  # the upload is committed when Windows closes the file, shortly after Copy-Item returns
  $dst = Join-Path $r1 'Uploads\upload.bin'
  $want = Hash $src
  $deadline = (Get-Date).AddMinutes(2)
  while ($true) {
    $h = $null
    try { $h = Hash $dst } catch { }
    if ($h -eq $want) { break }
    if ((Get-Date) -gt $deadline) { throw "copied file not complete in the account (hash $h)" }
    Start-Sleep -Milliseconds 500
  }
  $committed = $sw.Elapsed.TotalSeconds
  Rename-Item "$root\Uploads\upload.bin" 'renamed.bin'
  if (-not (Test-Path (Join-Path $r1 'Uploads\renamed.bin'))) { throw 'rename not applied in the account' }
  Remove-Item "$root\Uploads\renamed.bin"
  Remove-Item "$root\Uploads"
  if (Test-Path (Join-Path $r1 'Uploads')) { throw 'delete not applied in the account' }
  "copied 80 MiB into the account in $([math]::Round($copied,1)) s, upload committed after $([math]::Round($committed,1)) s (hash matches); renamed and deleted it"
}
Step 'live statistics via rc' {
  $s = Rc 'allcloud/status'
  $d = $s.drives[0]
  $script:report.statsBeforeUnmount = $d.stats
  "uploaded=$([math]::Round($d.stats.bytesUploaded/1MB))MiB dedupBlocks=$($d.stats.dedupBlocks) packed=$($d.stats.packedBlocks) dirty=$($d.stats.dirtyBytes)"
}
Step 'safe unmount (uploads pending data)' { Rc 'allcloud/drive/unmount' @{ id = 'citest01' } | Out-Null; Wait-Gone; 'unmounted' }
if ($pm) { & $pm /Terminate; Start-Sleep 5 }
Step 'remount' {
  Rc 'allcloud/drive/mount' @{ id = 'citest01' } | Out-Null
  $d = (Get-Date).AddSeconds(60); while (-not (Test-Path "$($Letter):\")) { if ((Get-Date) -gt $d) { throw 'no remount' }; Start-Sleep 1 }
  'mounted again'
}
Step 'verify after remount' {
  Run-Probe verify 'probe-verify1.json'
  'all hashes match'
}
function Run-Timed($file, $argList, $seconds, $label) {
  $p = Start-Process -FilePath $file -ArgumentList $argList -PassThru -NoNewWindow `
       -RedirectStandardOutput (Join-Path $Work "$label.out.txt") -RedirectStandardError (Join-Path $Work "$label.err.txt")
  if (-not $p.WaitForExit($seconds * 1000)) {
    try { (Rc 'allcloud/debug/stacks').stacks | Set-Content (Join-Path $Work "stacks-$label.txt") } catch { "stack dump failed: $_" | Set-Content (Join-Path $Work "stacks-$label.txt") }
    try { (Rc 'allcloud/status') | ConvertTo-Json -Depth 6 | Set-Content (Join-Path $Work "status-$label.json") } catch { }
    $p.Kill()
    throw "$label did not finish within $seconds s (engine stacks saved)"
  }
  return $p.ExitCode
}
Step 'copy a Go toolchain (~15k files) onto the drive' {
  $goroot = (& go env GOROOT)
  $code = Run-Timed 'robocopy.exe' @("`"$goroot`"", "$($Letter):\go", '/E', '/MT:16', '/NFL', '/NDL', '/NJH', '/NJS', '/NP', '/R:0') 1200 'robocopy'
  if ($code -ge 8) { throw "robocopy failed ($code)" }
  $n = (Get-ChildItem -Recurse -File "$($Letter):\go").Count
  $s = (Rc 'allcloud/status').drives[0].stats
  "$n files copied; dirty RAM $([math]::Round($s.dirtyBytes/1MB)) MiB, uploads running $($s.pendingUploads)"
}
Step 'compile with the toolchain stored on the drive' {
  New-Item -ItemType Directory -Force "$($Letter):\src\hello", "$($Letter):\gocache", "$($Letter):\gotmp" | Out-Null
  Set-Content "$($Letter):\src\hello\main.go" 'package main
import "fmt"
func main() { fmt.Println("hello from the cloud drive") }'
  Set-Content "$($Letter):\src\hello\go.mod" 'module hello'
  $env:GOROOT = "$($Letter):\go"; $env:GOCACHE = "$($Letter):\gocache"; $env:GOTMPDIR = "$($Letter):\gotmp"; $env:GOFLAGS = '-mod=mod'
  Push-Location "$($Letter):\src\hello"
  try {
    $code = Run-Timed "$($Letter):\go\bin\go.exe" @('build', '-o', "$($Letter):\src\hello\hello.exe", '.') 900 'gobuild'
    if ($code -ne 0) { throw "go build failed: $(Get-Content (Join-Path $Work 'gobuild.err.txt') -Raw)" }
    $out = & "$($Letter):\src\hello\hello.exe"
  } finally { Pop-Location; Remove-Item Env:GOROOT, Env:GOCACHE, Env:GOTMPDIR, Env:GOFLAGS -ErrorAction SilentlyContinue }
  if ($out -ne 'hello from the cloud drive') { throw "unexpected output $out" }
  "go.exe, compiler and linker ran from the drive; built exe printed: $out"
}
Step 'graceful engine shutdown' {
  Rc 'allcloud/shutdown' | Out-Null
  if (-not $script:proc.WaitForExit(300000)) { throw 'engine did not exit' }
  Wait-Gone
  "exit code $($script:proc.ExitCode)"
}
Step 'restart engine and verify persisted data' {
  $script:proc = Start-Engine
  Run-Probe verify 'probe-verify2.json'
  $out = & "$($Letter):\src\hello\hello.exe"
  "hashes match; exe on drive still runs: $out"
}
Step 'final shutdown' { Rc 'allcloud/shutdown' | Out-Null; $null = $script:proc.WaitForExit(300000); Wait-Gone; 'ok' }

# ---------------------------------------------------------------- disk audit
function DirSize($p) { (Get-ChildItem -Recurse -File -Force $p -ErrorAction SilentlyContinue | Measure-Object Length -Sum).Sum }
Step 'local disk audit: engine data directory' {
  $cloud = (DirSize $c1) + (DirSize $c2)
  $local = DirSize $data
  $files = Get-ChildItem -Recurse -File -Force $data | ForEach-Object { "$($_.FullName.Substring($data.Length)) $($_.Length)" }
  $report.localFiles = $files
  $report.cloudBytes = $cloud; $report.localBytes = $local
  if ($local -gt 0.02 * $cloud) { throw "local data dir holds $local bytes for $cloud bytes of cloud data" }
  "cloud stand-in holds $([math]::Round($cloud/1MB)) MiB; engine data dir (config, metadata journal, logs) $([math]::Round($local/1KB)) KiB"
}
if ($pm) {
  Step 'Process Monitor: engine file writes outside allowed folders' {
    $csv = Join-Path $Work 'procmon\trace.csv'
    & $pm /OpenLog (Join-Path $Work 'procmon\trace.pml') /SaveAs $csv /Quiet
    $deadline = (Get-Date).AddMinutes(15)
    while (-not (Test-Path $csv)) { if ((Get-Date) -gt $deadline) { throw 'CSV export timed out' }; Start-Sleep 2 }
    # wait until Process Monitor has finished writing the export
    while (Get-Process -Name 'Procmon*' -ErrorAction SilentlyContinue) {
      if ((Get-Date) -gt $deadline) { throw 'Process Monitor did not finish the export' }; Start-Sleep 2
    }
    $readable = $false
    while (-not $readable) {
      try { [IO.File]::Open($csv, 'Open', 'Read', 'None').Dispose(); $readable = $true }
      catch { if ((Get-Date) -gt $deadline) { throw }; Start-Sleep 2 }
    }
    $allowed = @($c1, $c2, $r1, $data) | ForEach-Object { $_.ToLowerInvariant() }
    $writes = Import-Csv $csv | Where-Object {
      $_.'Process Name' -eq 'allcloud-engine.exe' -and
      ($_.Operation -eq 'WriteFile' -or $_.Operation -eq 'SetEndOfFileInformationFile' -or $_.Operation -eq 'SetAllocationInformationFile')
    }
    # Allowed: stand-in cloud folders (incl. the stand-in account root for Cloud Files), the engine data directory, the drive itself,
    # NTFS metadata files ($LogFile, $Mft, ...) that journal those writes, and the
    # stderr capture file created by this test harness.
    $outside = $writes | Where-Object {
      $p = $_.Path.ToLowerInvariant()
      -not ($allowed | Where-Object { $p.StartsWith($_) }) -and -not $p.StartsWith("$($Letter.ToLower()):\") -and
      -not ($p -match '^[a-z]:\\\$') -and -not ($p -like '*\engine-stderr-*.txt')
    }
    $report.procmonEngineWrites = ($writes | Measure-Object).Count
    $report.procmonOutside = @($outside | Select-Object -First 50 | ForEach-Object { "$($_.Operation) $($_.Path) $($_.Detail)" })
    $inCloud = ($writes | Where-Object { $_.Path.ToLowerInvariant().StartsWith($c1.ToLowerInvariant()) -or $_.Path.ToLowerInvariant().StartsWith($c2.ToLowerInvariant()) } | Measure-Object).Count
    if ($inCloud -eq 0) { throw 'trace contains no engine writes to the stand-in cloud folders; capture did not work' }
    if (($outside | Measure-Object).Count -gt 0) { throw "engine wrote outside the allowed folders: $($report.procmonOutside -join '; ')" }
    "$($report.procmonEngineWrites) write operations by the engine, all inside stand-in cloud / metadata folders"
  }
}
$report.finished = (Get-Date).ToString('s')
$report | ConvertTo-Json -Depth 6 | Set-Content (Join-Path $Work 'report.json')
if ($failed) { exit 1 }
