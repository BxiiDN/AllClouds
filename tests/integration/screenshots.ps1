<# Runs the packaged app against an engine with two stand-in accounts and
   captures every page in light and dark theme. #>
param([Parameter(Mandatory)] [string] $AppDir, [Parameter(Mandatory)] [string] $Out)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms, System.Drawing
New-Item -ItemType Directory -Force $Out | Out-Null
$data = Join-Path $env:LOCALAPPDATA 'AllCloud'
$c1 = Join-Path $env:RUNNER_TEMP 'cloudA'; $c2 = Join-Path $env:RUNNER_TEMP 'cloudB'
New-Item -ItemType Directory -Force $data, $c1, $c2 | Out-Null
@{ version = 1
   accounts = @(@{ id = 't1'; provider = 'drive'; label = 'Google Drive'; added = 1 }, @{ id = 't2'; provider = 'terabox'; label = 'TeraBox'; added = 2 })
   drives = @(@{ id = 'shots01'; name = 'AllCloud'; letter = 'X'; accounts = @('t1', 't2'); blockSize = 4194304; autoMount = $true; created = 1 })
   settings = @{ mode = 'gaming' } } | ConvertTo-Json -Depth 5 | Set-Content -Encoding utf8 (Join-Path $data 'config.json')
@{ StartWithWindows = $false; CloseToTray = $false; AutoUpdate = $false } | ConvertTo-Json | Set-Content (Join-Path $data 'app.json')
$engine = Start-Process (Join-Path $AppDir 'allcloud-engine.exe') -ArgumentList @('run', '--data', "`"$data`"", '--test-store', "`"t1=$c1`"", '--test-store', "`"t2=$c2`"") -PassThru -WindowStyle Hidden
$deadline = (Get-Date).AddSeconds(60)
while (-not (Test-Path 'X:\')) { if ((Get-Date) -gt $deadline) { throw 'no drive' }; Start-Sleep 1 }
# some activity so the dashboard has numbers
New-Item -ItemType Directory -Force 'X:\SteamLibrary\steamapps\common\Sample Game' | Out-Null
$bytes = New-Object byte[] (64MB); (New-Object Random 1).NextBytes($bytes)
[IO.File]::WriteAllBytes('X:\SteamLibrary\steamapps\common\Sample Game\data.pak', $bytes)
function Shot($name) {
  $b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
  $bmp = New-Object System.Drawing.Bitmap $b.Width, $b.Height
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
  $bmp.Save((Join-Path $Out "$name.png"), [System.Drawing.Imaging.ImageFormat]::Png)
  $g.Dispose(); $bmp.Dispose()
}
foreach ($theme in 'Light', 'Dark') {
  foreach ($page in 'dashboard', 'drives', 'accounts', 'games', 'performance', 'settings') {
    $app = Start-Process (Join-Path $AppDir 'AllCloud.exe') -ArgumentList @("--page=$page", "--theme=$theme") -PassThru
    if ($page -eq 'dashboard') {
      Start-Sleep 4
      [IO.File]::ReadAllBytes('X:\SteamLibrary\steamapps\common\Sample Game\data.pak') | Out-Null
      Copy-Item 'X:\SteamLibrary\steamapps\common\Sample Game\data.pak' 'X:\copy.pak' -Force
      Start-Sleep 6
    } else { Start-Sleep 7 }
    Shot "$theme-$page"
    Stop-Process -Id $app.Id -Force
    Start-Sleep 1
  }
}
Stop-Process -Id $engine.Id -Force
$deadline = (Get-Date).AddSeconds(60); while (Test-Path 'X:\') { if ((Get-Date) -gt $deadline) { break }; Start-Sleep 1 }

# ---- empty state: first start, no accounts and no drives, user clicks through the pages
Remove-Item -Recurse -Force (Join-Path $data 'meta'), (Join-Path $data 'secrets') -ErrorAction SilentlyContinue
@{ version = 1; accounts = @(); drives = @(); settings = @{ mode = 'balanced' } } | ConvertTo-Json -Depth 5 | Set-Content -Encoding utf8 (Join-Path $data 'config.json')
$appLog = Join-Path $data 'logs\app.log'
Remove-Item $appLog -ErrorAction SilentlyContinue
$engine = Start-Process (Join-Path $AppDir 'allcloud-engine.exe') -ArgumentList @('run', '--data', "`"$data`"") -PassThru -WindowStyle Hidden
Start-Sleep 5
$app = Start-Process (Join-Path $AppDir 'AllCloud.exe') -ArgumentList @('--selftest-pages', '--theme=Light') -PassThru
$deadline = (Get-Date).AddSeconds(90)
while (-not ((Test-Path $appLog) -and (Select-String -Path $appLog -Pattern 'selftest: done' -Quiet))) {
  if ($app.HasExited) { throw "app closed while switching pages (exit code $($app.ExitCode)); log: $(Get-Content $appLog -Raw -ErrorAction SilentlyContinue)" }
  if ((Get-Date) -gt $deadline) { throw "page self-test did not finish; log: $(Get-Content $appLog -Raw -ErrorAction SilentlyContinue)" }
  Start-Sleep 1
}
Shot 'Empty-dashboard'
$errors = Select-String -Path $appLog -Pattern 'error|handler|opening page' | Where-Object { $_.Line -notmatch 'selftest' }
Get-Content $appLog
if ($app.HasExited) { throw 'app closed' }
if ($errors) { throw "errors logged while switching pages: $($errors -join '; ')" }
'page self-test passed: all pages opened twice with no errors and the app is still running'
Stop-Process -Id $app.Id -Force
Stop-Process -Id $engine.Id -Force
Get-ChildItem $Out
