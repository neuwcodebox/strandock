param(
 [string]$Server,
 [string]$Name,
 [string]$Description,
 [string]$WorkspaceRoot
)
$ErrorActionPreference = 'Stop'
$version = '@RELEASE_VERSION@'
$releaseKey = '@RELEASE_PUBLIC_KEY@'
$sha256 = '@WINDOWS_AMD64_SHA256@'
if ($version -notmatch '^v[0-9]+\.[0-9]+\.[0-9]+$') { throw 'Use the installer attached to a Strandock release.' }
# WOW64 exposes the native OS architecture separately from the PowerShell process.
$nativeArchitecture = $env:PROCESSOR_ARCHITEW6432
if ([string]::IsNullOrWhiteSpace($nativeArchitecture)) { $nativeArchitecture = $env:PROCESSOR_ARCHITECTURE }
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT -or $nativeArchitecture -ne 'AMD64') {
 throw "Unsupported platform ($nativeArchitecture). Windows amd64 is supported."
}
$releaseUrl = "https://github.com/neuwcodebox/strandock/releases/download/$version/strandock-windows-amd64.exe"
$dir = Join-Path $env:LOCALAPPDATA 'Strandock'
$dest = Join-Path $dir 'strandock.exe'
# Let the existing Worker supervisor handle subsequent updates.
if (Test-Path -LiteralPath $dest) { throw "Strandock is already installed at $dest. Use its worker commands to finish registration or inspect the existing installation." }
New-Item -ItemType Directory -Path $dir -Force | Out-Null
$tmp = Join-Path $dir ('strandock-download-' + [Guid]::NewGuid().ToString('N') + '.tmp')
try {
 Invoke-WebRequest -UseBasicParsing -Uri $releaseUrl -OutFile $tmp
 if ((Get-FileHash -LiteralPath $tmp -Algorithm SHA256).Hash -ne $sha256) { throw 'Checksum mismatch' }
 # File.Move without overwrite protects a concurrent installation.
 [System.IO.File]::Move($tmp, $dest)
 try {
  $userPath = [Environment]::GetEnvironmentVariable('Path','User')
  if (($userPath -split ';') -notcontains $dir) {
   $newPath = (($userPath, $dir) | Where-Object { $_ }) -join ';'
   [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
  }
 } catch { Write-Warning "To use strandock directly in new terminals, add $dir to your user PATH." }
 if (($env:Path -split ';') -notcontains $dir) { $env:Path += ";$dir" }
 $params = @('worker','register','--service','--release-key',$releaseKey)
 if ($Server) { $params += @('--server',$Server) }
 if ($Name) { $params += @('--name',$Name) }
 if ($Description) { $params += @('--description',$Description) }
 if ($PSBoundParameters.ContainsKey('WorkspaceRoot')) { $params += @('--workspace-root',$WorkspaceRoot) }
 & $dest @params
 if ($LASTEXITCODE -ne 0) { throw 'Registration or autostart failed; see the error above. Use strandock worker service install if registration succeeded.' }
 & $dest worker doctor
 if ($LASTEXITCODE -ne 0) { Write-Warning 'Worker installed; diagnostics reported an error.' }
 Write-Host "Installed $dest"
} finally {
 if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force }
}
