# Harness installer for Windows (PowerShell 5.1 or newer).
#
#   irm https://gurcuff91.github.io/harness/install.ps1 | iex
#
# It picks the release asset for this machine (x64 or ARM64), verifies it against
# the release's SHA256SUMS.txt, installs harness.exe (no administrator) and puts
# its folder on your user PATH.
#
# To pass options, download the script and run it:
#   irm https://gurcuff91.github.io/harness/install.ps1 -OutFile install.ps1
#   .\install.ps1 -Version v0.139.0
#
# The same can be set with HARNESS_VERSION, HARNESS_INSTALL_DIR and
# HARNESS_NO_MODIFY_PATH=1. HARNESS_DOWNLOAD_URL replaces the place the assets are
# downloaded from (a mirror; the layout must be the same as a release's).
#
# Everything lives in Install-Harness, called on the LAST line: a download cut
# short never runs half an installer.

param(
    [string]$Version = $env:HARNESS_VERSION,
    [string]$Dir = $env:HARNESS_INSTALL_DIR,
    [switch]$NoModifyPath
)

function Install-Harness {
    param([string]$Version, [string]$Dir, [bool]$ModifyPath)

    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'   # Invoke-WebRequest is far slower with the progress bar
    $repo = 'gurcuff91/harness'

    # Windows PowerShell 5.1 may not offer TLS 1.2 to GitHub by default.
    try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch { }

    # A 32-bit PowerShell on a 64-bit Windows reports x86; the real one is in
    # PROCESSOR_ARCHITEW6432.
    $machine = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    switch ($machine) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { throw "unsupported architecture: $machine" }
    }

    if (-not $Dir) { $Dir = Join-Path $env:LOCALAPPDATA 'Programs\harness' }

    if (-not $Version) {
        # /releases/latest redirects to /releases/tag/<version>: no API, no rate limit.
        try {
            $req = [Net.HttpWebRequest]::Create("https://github.com/$repo/releases/latest")
            $req.AllowAutoRedirect = $false
            $req.Method = 'HEAD'
            $res = $req.GetResponse()
            $location = $res.Headers['Location']
            $res.Close()
        } catch {
            throw "could not find the latest release (network down, or no release published): $($_.Exception.Message)"
        }
        if ($location -notmatch '/tag/(v[0-9][^/]*)$') { throw "could not find the latest release (unexpected redirect: $location)" }
        $Version = $Matches[1]
    }
    if ($Version -notmatch '^v') { $Version = "v$Version" }

    $asset = "harness-$Version-windows-$arch.zip"
    $base = if ($env:HARNESS_DOWNLOAD_URL) { $env:HARNESS_DOWNLOAD_URL } else { "https://github.com/$repo/releases/download/$Version" }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("harness-install-" + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "Installing harness $Version for windows-$arch"
        try {
            Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile (Join-Path $tmp $asset)
        } catch {
            throw "could not download $base/$asset (is $Version a release with a windows-$arch build?): $($_.Exception.Message)"
        }
        try {
            Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS.txt" -OutFile (Join-Path $tmp 'SHA256SUMS.txt')
        } catch {
            throw "could not download SHA256SUMS.txt: $($_.Exception.Message)"
        }

        $want = $null
        foreach ($line in Get-Content (Join-Path $tmp 'SHA256SUMS.txt')) {
            if ($line -match '^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $asset) { $want = $Matches[1].ToLower(); break }
        }
        if (-not $want) { throw "$asset is not listed in SHA256SUMS.txt" }
        $got = (Get-FileHash -Algorithm SHA256 -Path (Join-Path $tmp $asset)).Hash.ToLower()
        if ($got -ne $want) { throw "checksum mismatch for $asset (expected $want, got $got); nothing was installed" }
        Write-Host 'Checksum verified.'

        $x = Join-Path $tmp 'x'
        Expand-Archive -Path (Join-Path $tmp $asset) -DestinationPath $x -Force
        $exe = Join-Path $x 'harness.exe'
        if (-not (Test-Path $exe)) { throw "$asset does not contain harness.exe" }

        New-Item -ItemType Directory -Force -Path $Dir | Out-Null
        $dest = Join-Path $Dir 'harness.exe'
        $old = Join-Path $Dir 'harness.exe.old'
        # A running harness.exe cannot be overwritten, but it CAN be renamed: move
        # it aside, then put the new one in place. The .old goes on the next run.
        Remove-Item -Force -ErrorAction SilentlyContinue $old
        if (Test-Path $dest) { Move-Item -Force $dest $old }
        try {
            Copy-Item -Force $exe $dest
        } catch {
            if (Test-Path $old) { Move-Item -Force $old $dest }
            throw "cannot install to ${dest}: $($_.Exception.Message)"
        }

        $installed = (& $dest --version 2>&1 | Out-String).Trim()
        if ($LASTEXITCODE -ne 0) { throw "the installed binary does not run: $installed" }
        Write-Host "Installed $dest ($installed)."
    } finally {
        Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $tmp
    }

    # The user PATH (never the machine's: no administrator needed).
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $entries = @(); if ($userPath) { $entries = $userPath -split ';' | Where-Object { $_ } }
    $already = $entries | Where-Object { $_.TrimEnd('\') -ieq $Dir.TrimEnd('\') }
    if ($already) {
        # on the user PATH already
    } elseif ($ModifyPath) {
        try {
            [Environment]::SetEnvironmentVariable('Path', (($entries + $Dir) -join ';'), 'User')
            Write-Host "Added $Dir to your PATH. Open a new terminal to use it."
        } catch {
            Write-Host "Could not edit your PATH. Add this folder to it:"
            Write-Host "  $Dir"
        }
    } else {
        Write-Host "$Dir is not on your PATH. Add this folder to it:"
        Write-Host "  $Dir"
    }
    # This session, so `harness` works right now.
    if (-not (($env:Path -split ';') | Where-Object { $_.TrimEnd('\') -ieq $Dir.TrimEnd('\') })) {
        $env:Path = "$Dir;$env:Path"
    }
    Write-Host "Run 'harness' to start."
}

$modify = -not $NoModifyPath
if ($env:HARNESS_NO_MODIFY_PATH -match '^(1|true|yes)$') { $modify = $false }
Install-Harness -Version $Version -Dir $Dir -ModifyPath $modify
