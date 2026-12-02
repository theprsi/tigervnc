# Installs (or repairs and starts) the TigerVNC transfer helper for the
# current user, then shows the pairing token. Run in the desktop session:
#   powershell -ep bypass -c "irm https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/install.ps1 | iex"
$ErrorActionPreference = 'Stop'
$u = 'https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/vncxfer-windows-amd64.exe'
$sha = '@SHA256_WINDOWS@'
$t = Join-Path $env:TEMP "vncxfer-setup-$PID.exe"
Write-Host 'Downloading the TigerVNC transfer helper...'
Invoke-WebRequest -UseBasicParsing $u -OutFile $t
if ((Get-FileHash -Algorithm SHA256 $t).Hash -ne $sha) { Remove-Item $t; throw 'Download corrupt (SHA-256 mismatch)' }
& $t install --pair
Remove-Item $t -ErrorAction SilentlyContinue
