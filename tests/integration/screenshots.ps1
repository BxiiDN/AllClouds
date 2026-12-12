<# Runs the packaged AllCloud.exe (engine built in) with two stand-in accounts,
   captures every page in light and dark theme, then checks the first-start
   state (no accounts, no drives) by switching through all pages. #>
param([Parameter(Mandatory)] [string] $AppDir, [Parameter(Mandatory)] [string] $Out)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms, System.Drawing
New-Item -ItemType Directory -Force $Out | Out-Null
$exe = Join-Path $AppDir 'AllCloud.exe'
$data = Join-Path $env:LOCALAPPDATA 'AllCloud'
$c1 = Join-Path $env:RUNNER_TEMP 'cloudA'; $c2 = Join-Path $env:RUNNER_TEMP 'cloudB'
New-Item -ItemType Directory -Force $data, $c1, $c2 | Out-Null
@{ version = 1
   accounts = @(@{ id = 't1'; provider = 'drive'; label = 'Google Drive'; added = 1 }, @{ id = 't2'; provider = 'terabox'; label = 'TeraBox'; added = 2 })
   drives = @(@{ id = 'shots01'; name = 'AllCloud'; letter = 'X'; accounts = @('t1', 't2'); blockSize = 4194304; autoMount = $true; created = 1 })
   settings = @{ mode = 'gaming' } } | ConvertTo-Json -Depth 5 | Set-Content -Encoding utf8 (Join-Path $data 'config.json')
@{ StartWithWindows = $false; CloseToTray = $false; AutoUpdate = $false } | ConvertTo-Json | Set-Content (Join-Path $data 'app.json')
$stores = @("--test-store=t1=$c1", "--test-store=t2=$c2")

function Shot($name) {
  $b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
  $bmp = New-Object System.Drawing.Bitmap $b.Width, $b.Height
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
  $bmp.Save((Join-Path $Out "$name.png"), [System.Drawing.Imaging.ImageFormat]::Png)
  $g.Dispose(); $bmp.Dispose()
}
function Wait-Drive { $d = (Get-Date).AddSeconds(90); while (-not (Test-Path 'X:\')) { if ((Get-Date) -gt $d) { throw 'drive X: did not appear' }; Start-Sleep 1 } }
function Wait-NoDrive { $d = (Get-Date).AddSeconds(60); while (Test-Path 'X:\') { if ((Get-Date) -gt $d) { break }; Start-Sleep 1 } }
function Stop-App($p) { Stop-Process -Id $p.Id -Force; $null = $p.WaitForExit(30000); Wait-NoDrive }

$procs = @()
$first = $true
foreach ($theme in 'Light', 'Dark') {
  foreach ($page in 'dashboard', 'drives', 'accounts', 'games', 'performance', 'settings') {
    $app = Start-Process $exe -ArgumentList (@("--page=$page", "--theme=$theme") + $stores) -PassThru
    Wait-Drive
    if ($first) {
      # one process only: the engine runs inside AllCloud.exe
      $procs = @(Get-Process | Where-Object { $_.ProcessName -like 'allcloud*' } | ForEach-Object ProcessName)
      if ($procs.Count -ne 1) { throw "expected one AllCloud process, found: $($procs -join ', ')" }
      New-Item -ItemType Directory -Force 'X:\SteamLibrary\steamapps\common\Sample Game' | Out-Null
      $bytes = New-Object byte[] (64MB); (New-Object Random 1).NextBytes($bytes)
      [IO.File]::WriteAllBytes('X:\SteamLibrary\steamapps\common\Sample Game\data.pak', $bytes)
      $first = $false
    }
    if ($page -eq 'dashboard') {
      Start-Sleep 3
      Copy-Item 'X:\SteamLibrary\steamapps\common\Sample Game\data.pak' 'X:\copy.pak' -Force
      Start-Sleep 6
    } else { Start-Sleep 6 }
    Shot "$theme-$page"
    Stop-App $app
  }
}
"process check: $($procs -join ', ')"

# ---- first start: no accounts, no drives; switch through every page twice
Remove-Item -Recurse -Force (Join-Path $data 'meta'), (Join-Path $data 'secrets') -ErrorAction SilentlyContinue
@{ version = 1; accounts = @(); drives = @(); settings = @{ mode = 'balanced' } } | ConvertTo-Json -Depth 5 | Set-Content -Encoding utf8 (Join-Path $data 'config.json')
$appLog = Join-Path $data 'logs\app.log'
Remove-Item $appLog -ErrorAction SilentlyContinue
$app = Start-Process $exe -ArgumentList @('--selftest-pages', '--theme=Light') -PassThru
$deadline = (Get-Date).AddSeconds(120)
while (-not ((Test-Path $appLog) -and (Select-String -Path $appLog -Pattern 'selftest: done' -Quiet))) {
  if ($app.HasExited) { throw "app closed while switching pages (exit code $($app.ExitCode)); log: $(Get-Content $appLog -Raw -ErrorAction SilentlyContinue)" }
  if ((Get-Date) -gt $deadline) { Shot 'Empty-timeout'; throw "page self-test did not finish; log: $(Get-Content $appLog -Raw -ErrorAction SilentlyContinue)" }
  Start-Sleep 1
}
Shot 'Empty-dashboard'
Get-Content $appLog
$errors = Select-String -Path $appLog -Pattern 'error|handler|opening page|fatal' | Where-Object { $_.Line -notmatch 'selftest' }
if ($app.HasExited) { throw 'app closed' }
if ($errors) { throw "errors logged while switching pages: $($errors -join '; ')" }
'page self-test passed: all pages opened twice with no errors and the app kept running'
Stop-Process -Id $app.Id -Force
Get-ChildItem $Out
