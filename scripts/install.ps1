# Installs TELETYPE on Windows:
#
#   irm https://github.com/ascii-computer/teletype/releases/latest/download/install.ps1 | iex
#
# Environment:
#   TELETYPE_VERSION      a release tag like v0.1.0 (default: the latest release)
#   TELETYPE_INSTALL_DIR  where the binaries go (default: %LOCALAPPDATA%\Programs\teletype)
#   TELETYPE_REPO         the GitHub repository releases come from
#   TELETYPE_BASE_URL     download from here instead (a mirror holding checksums.txt and the archives)
#   TELETYPE_NO_MODIFY_PATH  set to 1 to leave PATH alone
#
# Runs as a function so an error never closes the window it was piped into.

function Install-Teletype {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is far slower with it
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

  $repo = if ($env:TELETYPE_REPO) { $env:TELETYPE_REPO } else { 'ascii-computer/teletype' }
  $version = if ($env:TELETYPE_VERSION) { $env:TELETYPE_VERSION } else { 'latest' }
  $dir = if ($env:TELETYPE_INSTALL_DIR) { $env:TELETYPE_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\teletype' }

  $cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  $arch = switch ($cpu) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "TELETYPE doesn't have a build for $cpu" }
  }
  $asset = "teletype_windows_$arch.zip"
  $base = if ($env:TELETYPE_BASE_URL) { $env:TELETYPE_BASE_URL.TrimEnd('/') } elseif ($version -eq 'latest') { "https://github.com/$repo/releases/latest/download" } else { "https://github.com/$repo/releases/download/$version" }

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ("teletype-" + [Guid]::NewGuid())
  New-Item -ItemType Directory -Path $tmp | Out-Null
  try {
    Write-Host "Downloading TELETYPE ($version, windows/$arch)..."
    Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile (Join-Path $tmp 'checksums.txt')
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile (Join-Path $tmp $asset)

    $line = Get-Content (Join-Path $tmp 'checksums.txt') | Where-Object { $_ -match ("  " + [Regex]::Escape($asset) + '$') } | Select-Object -First 1
    if (-not $line) { throw "checksums.txt doesn't list $asset" }
    $want = ($line -split '\s+')[0].ToLower()
    $got = (Get-FileHash -Algorithm SHA256 (Join-Path $tmp $asset)).Hash.ToLower()
    if ($want -ne $got) { throw "checksum mismatch for $asset; not installing it" }

    $x = Join-Path $tmp 'x'
    Expand-Archive -Path (Join-Path $tmp $asset) -DestinationPath $x
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    foreach ($f in 'teletype.exe', 'teletypew.exe', 'teletype-harness-host.mjs') {
      $src = Join-Path $x $f
      if (-not (Test-Path $src)) { throw "$asset has no $f" }
      $dst = Join-Path $dir $f
      # A running program can't be overwritten, but it can be renamed out of the way.
      if (Test-Path $dst) {
        Remove-Item "$dst.old" -Force -ErrorAction SilentlyContinue
        Rename-Item $dst "$f.old"
      }
      Copy-Item $src $dst
      Remove-Item "$dst.old" -Force -ErrorAction SilentlyContinue
    }
  } finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
  }

  $exe = Join-Path $dir 'teletype.exe'
  $installed = & $exe version
  Write-Host "Installed TELETYPE $installed in $dir"

  # Put it on the user's PATH (new terminals) and this session's.
  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  $parts = @($userPath -split ';' | Where-Object { $_ })
  if ($parts -notcontains $dir -and $env:TELETYPE_NO_MODIFY_PATH -ne '1') {
    [Environment]::SetEnvironmentVariable('Path', (($parts + $dir) -join ';'), 'User')
    Write-Host "Added $dir to your PATH (open a new terminal to use it everywhere)."
  }
  if (($env:Path -split ';') -notcontains $dir) { $env:Path = "$env:Path;$dir" }

  # A node already running as a service picks up the new binary.
  $service = $null -ne (Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run' -Name 'TELETYPE' -ErrorAction SilentlyContinue)
  if ($service) {
    & $exe service restart
  }

  if (-not (Get-Command node -ErrorAction SilentlyContinue)) {
    Write-Host ''
    Write-Host 'Note: Claude Code and Codex sessions need Node.js 22 or newer (https://nodejs.org).'
  }
  if (-not $service) {
    Write-Host ''
    Write-Host 'Next:'
    Write-Host '  teletype service install   # run the node in the background, started at login'
    Write-Host '  teletype harnesses         # check Claude Code / Codex are signed in'
    Write-Host '  teletype invite            # then `teletype join CODE` on your next machine'
    Write-Host '  start http://127.0.0.1:7340  # the web UI'
  }
}

Install-Teletype
