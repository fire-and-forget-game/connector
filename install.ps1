# Installs faf-connector from the GitHub releases on Windows (run it again to
# update):
#
#   irm https://fire-and-forget.app/connector.ps1 | iex
#
# Environment:
#   FAF_VERSION      release tag to install, e.g. v0.1.0 (default: latest)
#   FAF_INSTALL_DIR  where to put the binary (default: %LOCALAPPDATA%\Programs\faf-connector)

& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is slow with the progress bar
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

  $repo = 'fire-and-forget-game/connector'

  # A 32-bit or emulated shell reports its own architecture; prefer the machine's.
  $machine = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  $arch = switch ($machine) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "faf: unsupported architecture: $machine (amd64 and arm64 are supported)" }
  }
  $asset = "faf-connector-windows-$arch.exe"

  $version = if ($env:FAF_VERSION) { $env:FAF_VERSION } else { 'latest' }
  $base = if ($version -eq 'latest') {
    "https://github.com/$repo/releases/latest/download"
  } else {
    "https://github.com/$repo/releases/download/$version"
  }

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ("faf-" + [Guid]::NewGuid())
  New-Item -ItemType Directory -Path $tmp | Out-Null
  try {
    Write-Host "faf: downloading $asset ($version)"
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile "$tmp\$asset"
    Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile "$tmp\SHA256SUMS"

    $want = Get-Content "$tmp\SHA256SUMS" |
      ForEach-Object { $f = $_ -split '\s+'; if ($f[1] -eq $asset) { $f[0] } } |
      Select-Object -First 1
    if (-not $want) { throw "faf: $asset is not listed in SHA256SUMS" }
    $got = (Get-FileHash -Algorithm SHA256 "$tmp\$asset").Hash.ToLower()
    if ($got -ne $want.ToLower()) { throw "faf: checksum mismatch for $asset (expected $want, got $got)" }

    $dir = if ($env:FAF_INSTALL_DIR) { $env:FAF_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\faf-connector' }
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $bin = Join-Path $dir 'faf-connector.exe'
    Move-Item -Force "$tmp\$asset" $bin
  } finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
  }

  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (-not (($userPath -split ';') -contains $dir)) {
    [Environment]::SetEnvironmentVariable('Path', (@($userPath, $dir) | Where-Object { $_ }) -join ';', 'User')
    $env:Path = "$env:Path;$dir"
    Write-Host "faf: added $dir to your PATH (new terminals pick it up)"
  }

  Write-Host "faf: installed $(& $bin --version 2>&1 | Select-Object -First 1) to $bin"
  if (-not (Get-Command kubectl -ErrorAction SilentlyContinue)) {
    Write-Host 'faf: the connector also needs kubectl: https://kubernetes.io/docs/tasks/tools/'
  }
  Write-Host 'faf: next: run faf-connector (it asks for your token), or the command shown in the game'
}
