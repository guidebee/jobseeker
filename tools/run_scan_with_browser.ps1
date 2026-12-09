<#
.SYNOPSIS
  Rebuild jobseeker.exe, start puppeteer-service, wait until it is healthy, run `jobseeker scan`, then stop the service.

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File C:\workspace\jobseeker\tools\run_scan_with_browser.ps1
  powershell -ExecutionPolicy Bypass -File C:\workspace\jobseeker\tools\run_scan_with_browser.ps1 -Board seek -Limit 5

.NOTES
  This uses the stealth browser path for SEEK/Indeed. Run it only once the hub or email has confirmed
  that the agent running it may use that path.
#>
param(
  [ValidateSet("all", "seek", "linkedin", "indeed")][string]$Board = "all",
  [int]$Limit = 0,
  [int]$Port = 3001,
  [int]$WaitSeconds = 60,
  [switch]$SkipBuild
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot          # ...\jobseeker
$svcDir = Join-Path $root "puppeteer-service"
$svc = $null
$exit = 1

Push-Location $root
try {
  if (-not $SkipBuild) {
    Write-Host "[run] building jobseeker.exe"
    go build -o jobseeker.exe ./cmd/jobseeker
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
  }

  $env:PUPPETEER_SERVICE_PORT = "$Port"
  $env:PUPPETEER_SERVICE_URL = "http://localhost:$Port"

  # Refuse to start a second service on a busy port.
  $busy = Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue
  if ($busy) { throw "port $Port is already in use (pid $($busy[0].OwningProcess)); stop it or pass -Port" }

  Write-Host "[run] starting puppeteer-service on :$Port"
  $log = Join-Path $svcDir "service.log"
  $svc = Start-Process -FilePath "cmd.exe" -ArgumentList "/c", "npm start > `"$log`" 2>&1" `
         -WorkingDirectory $svcDir -PassThru -WindowStyle Hidden

  $ok = $false
  for ($i = 0; $i -lt $WaitSeconds; $i++) {
    if ($svc.HasExited) { throw "puppeteer-service exited early; see $log" }
    try {
      if ((Invoke-WebRequest "http://localhost:$Port/health" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200) { $ok = $true; break }
    } catch { Start-Sleep -Seconds 1 }
  }
  if (-not $ok) { throw "puppeteer-service not healthy after ${WaitSeconds}s; see $log" }
  Write-Host "[run] puppeteer-service is healthy"

  $args = @("scan", "--board", $Board)
  if ($Limit -gt 0) { $args += @("--limit", "$Limit") }
  Write-Host "[run] jobseeker.exe $($args -join ' ')"
  & (Join-Path $root "jobseeker.exe") @args
  $exit = $LASTEXITCODE
}
catch {
  Write-Host "[run] ERROR: $_" -ForegroundColor Red
}
finally {
  if ($svc -and -not $svc.HasExited) {
    Write-Host "[run] stopping puppeteer-service"
    taskkill /PID $svc.Id /T /F | Out-Null
  }
  Pop-Location
}
exit $exit
