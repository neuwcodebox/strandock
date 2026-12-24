param(
 [Parameter(Mandatory=$true)][string]$ReleaseUrl,
 [Parameter(Mandatory=$true)][string]$Sha256,
 [string]$Server,
 [string]$Name,
 [string]$Description,
 [string]$ReleaseKey
)
$ErrorActionPreference = "Stop"
if (-not $ReleaseUrl.StartsWith("https://")) { throw "HTTPS required" }
$dir = Join-Path $env:LOCALAPPDATA "Strandock"
New-Item -ItemType Directory -Path $dir -Force | Out-Null
$tmp = Join-Path $dir "strandock-download.tmp"
try {
 Invoke-WebRequest -Uri $ReleaseUrl -OutFile $tmp
 if ((Get-FileHash -Path $tmp -Algorithm SHA256).Hash -ne $Sha256) { throw "Checksum mismatch" }
 $dest = Join-Path $dir "strandock.exe"
 Move-Item $tmp $dest -Force
 $params = @("worker","register","--service")
 if ($Server) { $params += @("--server",$Server) }
 if ($Name) { $params += @("--name",$Name) }
 if ($Description) { $params += @("--description",$Description) }
 if ($ReleaseKey) { $params += @("--release-key",$ReleaseKey) }
 & $dest @params
 if ($LASTEXITCODE -ne 0) { throw "Registration failed" }
 Write-Host "Installed $dest"
} finally {
 if (Test-Path $tmp) { Remove-Item $tmp -Force }
}
