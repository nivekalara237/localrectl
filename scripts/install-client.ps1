# Installs localrectl for the current user, without administrator rights, on Windows.
#
#   irm https://getw.localregistry.dev/localrectl | iex
#
# irm | iex passes no option: set these variables first if needed.
#   $env:LOCALRECTL_VERSION      the version to install, such as 0.4.0 or 0.5.0-rc.1 (default: the latest stable)
#   $env:LOCALRECTL_INSTALL_DIR  the folder of the binary (default: %LOCALAPPDATA%\Programs\localrectl)
#   $env:LOCALRECTL_SERVER_URL   the server written in %USERPROFILE%\.lr\config when the script creates it

# Get-LatestLocalrectlVersion returns the latest stable version, read from the redirection of
# /releases/latest: GitHub leaves the prereleases out of it.
function Get-LatestLocalrectlVersion {
    param([string]$ReleasesUrl)

    $request = [System.Net.WebRequest]::Create("$ReleasesUrl/latest")
    $request.Method = 'HEAD'
    $request.AllowAutoRedirect = $false
    try {
        $response = $request.GetResponse()
        $location = $response.Headers['Location']
        $response.Close()
    } catch {
        throw "install.ps1: cannot reach $ReleasesUrl/latest: $($_.Exception.Message)"
    }
    if ($location -notmatch '/tag/v(.+)$') {
        throw "install.ps1: cannot find the latest version on ${ReleasesUrl}: set `$env:LOCALRECTL_VERSION"
    }
    return $Matches[1]
}

# Get-LocalrectlArch returns the processor part of the archive names: amd64 or arm64.
function Get-LocalrectlArch {
    $processor = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    switch ($processor) {
        'AMD64' { return 'amd64' }
        'ARM64' { return 'arm64' }
        default { throw "install.ps1: the $processor processor is not supported: localrectl is built for amd64 and arm64" }
    }
}

# Test-LocalrectlChecksum throws unless the archive has the sha256 listed for it in the checksums file.
function Test-LocalrectlChecksum {
    param([string]$ArchivePath, [string]$ChecksumsPath)

    $archiveName = Split-Path -Leaf $ArchivePath
    $expectedSha256 = Get-Content $ChecksumsPath |
        ForEach-Object { $fields = $_ -split '\s+'; if ($fields[1] -eq $archiveName) { $fields[0] } } |
        Select-Object -First 1
    if (-not $expectedSha256) {
        throw "install.ps1: $archiveName is not listed in $(Split-Path -Leaf $ChecksumsPath)"
    }
    $actualSha256 = (Get-FileHash -Algorithm SHA256 -Path $ArchivePath).Hash.ToLowerInvariant()
    if ($actualSha256 -ne $expectedSha256.ToLowerInvariant()) {
        throw "install.ps1: $archiveName is corrupted: sha256 $actualSha256, expected $expectedSha256"
    }
}

# New-LocalrectlConfig creates %USERPROFILE%\.lr\config, readable by the current user only, with the
# server URL. An existing config file is never touched.
function New-LocalrectlConfig {
    param([string]$ServerUrl, [string]$Repository)

    $configDir = Join-Path $HOME '.lr'
    foreach ($name in 'config', 'config.yaml', 'config.yml') {
        $existingFile = Join-Path $configDir $name
        if (Test-Path -LiteralPath $existingFile) {
            Write-Host "Config file kept: $existingFile"
            return
        }
    }
    New-Item -ItemType Directory -Force -Path $configDir | Out-Null
    $configFile = Join-Path $configDir 'config'
    $content = @"
# localrectl config file: https://github.com/$Repository#the-config-file
server:
  url: "$ServerUrl"
  # The upload token: set LOCAL_REGISTRY_UPLOAD_TOKEN rather than writing it here.
  # upload-token: "your-token"
  # Or a username and a password: run 'localrectl login', which checks them and saves them here,
  # the password encoded in base64.
  # basic:
  #   username: "publisher"
  #   password: "base64-of-your-password"
"@
    [System.IO.File]::WriteAllText($configFile, $content + "`n")

    $currentUser = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
    $acl = New-Object System.Security.AccessControl.FileSecurity
    $acl.SetAccessRuleProtection($true, $false)
    $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($currentUser, 'FullControl', 'Allow')))
    Set-Acl -LiteralPath $configFile -AclObject $acl
    Write-Host "Config file created: $configFile (readable by $currentUser only)"
}

# Add-LocalrectlToPath adds the folder to the PATH of the current user, and of this session.
function Add-LocalrectlToPath {
    param([string]$InstallDir)

    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $userPathEntries = if ($userPath) { $userPath -split ';' } else { @() }
    if ($userPathEntries -notcontains $InstallDir) {
        $newUserPath = (@($userPathEntries | Where-Object { $_ }) + $InstallDir) -join ';'
        [Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')
        Write-Host "Added to your PATH: $InstallDir (open a new terminal to use it everywhere)"
    }
    if (($env:Path -split ';') -notcontains $InstallDir) {
        $env:Path = "$env:Path;$InstallDir"
    }
}

# Install-Localrectl downloads, checks and installs localrectl, then its config file.
function Install-Localrectl {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repository = 'nivekalara237/localrectl'
    $releasesUrl = "https://github.com/$repository/releases"
    $version = $env:LOCALRECTL_VERSION
    $installDir = if ($env:LOCALRECTL_INSTALL_DIR) { $env:LOCALRECTL_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\localrectl' }
    $serverUrl = if ($env:LOCALRECTL_SERVER_URL) { $env:LOCALRECTL_SERVER_URL } else { 'http://localhost:8077' }

    if ($serverUrl -notmatch '^https?://\S+$' -or $serverUrl -match '["\\]') {
        throw "install.ps1: LOCALRECTL_SERVER_URL $serverUrl must start with http:// or https://, without quotes, backslashes or spaces"
    }
    if (-not $version) {
        $version = Get-LatestLocalrectlVersion -ReleasesUrl $releasesUrl
    }
    $version = $version -replace '^v', ''
    if ($version -notmatch '^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$') {
        throw "install.ps1: LOCALRECTL_VERSION $version is not a version such as 0.4.0 or 0.5.0-rc.1"
    }

    $archiveName = "localrectl_${version}_windows_$(Get-LocalrectlArch).zip"
    $checksumsName = "localrectl_${version}_checksums.txt"
    $downloadUrl = "$releasesUrl/download/v$version"
    $workDir = Join-Path ([System.IO.Path]::GetTempPath()) ("localrectl-" + [System.Guid]::NewGuid())
    New-Item -ItemType Directory -Path $workDir | Out-Null

    try {
        Write-Host "Downloading localrectl $version ($archiveName)"
        try {
            Invoke-WebRequest -UseBasicParsing -Uri "$downloadUrl/$archiveName" -OutFile (Join-Path $workDir $archiveName)
            Invoke-WebRequest -UseBasicParsing -Uri "$downloadUrl/$checksumsName" -OutFile (Join-Path $workDir $checksumsName)
        } catch {
            throw "install.ps1: cannot download localrectl $version from ${downloadUrl}: check that the version exists on $releasesUrl ($($_.Exception.Message))"
        }
        Test-LocalrectlChecksum -ArchivePath (Join-Path $workDir $archiveName) -ChecksumsPath (Join-Path $workDir $checksumsName)
        Expand-Archive -Path (Join-Path $workDir $archiveName) -DestinationPath (Join-Path $workDir 'archive')

        New-Item -ItemType Directory -Force -Path $installDir | Out-Null
        $installedBinary = Join-Path $installDir 'localrectl.exe'
        Copy-Item -Path (Join-Path $workDir 'archive\localrectl.exe') -Destination "$installedBinary.new" -Force
        Move-Item -Path "$installedBinary.new" -Destination $installedBinary -Force
    } finally {
        Remove-Item -Recurse -Force -Path $workDir -ErrorAction SilentlyContinue
    }
    Write-Host "Installed: $installedBinary"
    & $installedBinary version

    New-LocalrectlConfig -ServerUrl $serverUrl -Repository $repository
    Add-LocalrectlToPath -InstallDir $installDir

    Write-Host ''
    Write-Host 'Next steps:'
    Write-Host '  localrectl ping      # check the server of %USERPROFILE%\.lr\config'
    Write-Host '  localrectl config    # show the settings and where each one comes from'
}

Install-Localrectl
