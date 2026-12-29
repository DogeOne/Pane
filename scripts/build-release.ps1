# Windows PowerShell 5.1. Run after populating the Go and Gradle caches.
[CmdletBinding()]
param(
    [ValidatePattern('^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$')]
    [string]$Version = '1.2.1',
    [string]$OutputDir = '',
    [switch]$GenerateLocalKeystore,
    [switch]$SkipTests
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2.0

$root = Split-Path -Parent $PSScriptRoot
if (!$OutputDir) { $OutputDir = "$root\build\release" }
$OutputDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDir)
$defaultJdk = 'D:\Program Files\Java\jdk-17.0.4'
$defaultSdk = 'D:\Android\Sdk'
$signingVars = 'PANE_KEYSTORE_PATH','PANE_KEYSTORE_PASSWORD','PANE_KEY_ALIAS','PANE_KEY_PASSWORD'

function Resolve-ToolDirectory([string[]]$Candidates, [string[]]$Files) {
    foreach ($dir in $Candidates) {
        if (!$dir) { continue }
        # Test-Path accepts dangling WinGet links on Windows PowerShell 5.1.
        try {
            $path = (Resolve-Path -LiteralPath $dir -ErrorAction Stop).ProviderPath
            foreach ($file in $Files) {
                [IO.File]::OpenRead("$path\$file").Dispose()
            }
        } catch { continue }
        return $path
    }
    throw "Could not find toolchain with $Files"
}

function Get-PathDirectory([string]$Name) {
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($tool in Get-Command $Name -All -CommandType Application -ErrorAction SilentlyContinue) {
        $dir = Split-Path -Parent $tool.Source
        if ($seen.Add($dir)) { $dir }
    }
}

# In Windows PowerShell even successful commands write diagnostics to stderr.
# Pipe both streams so we also wait for redirected Windows GUI executables.
function Invoke-Checked([string]$Program, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    # A failed launch can leave the previous command's exit code intact.
    $global:LASTEXITCODE = $null
    try {
        $lines = @(& $Program @Arguments 2>&1 | ForEach-Object {
            if ($_ -is [System.Management.Automation.ErrorRecord] -and
                $_.Exception -isnot [System.Management.Automation.RemoteException]) {
                throw $_
            }
            $_.ToString()
        })
    } catch {
        throw "Failed to run $Program ($($_.Exception.Message))"
    }
    if ($LASTEXITCODE -isnot [int] -or $LASTEXITCODE -ne 0) {
        throw ("Failed ($LASTEXITCODE) $Program $Arguments" + [Environment]::NewLine + ($lines -join [Environment]::NewLine))
    }
    $lines
}

function Invoke-Android([string[]]$Tasks) {
    if ($jdk -eq $defaultJdk -and $sdk -eq $defaultSdk) {
        Invoke-Checked "$PSHOME\powershell.exe" (@('-NoProfile','-ExecutionPolicy','Bypass','-File',
            "$PSScriptRoot\build-android.ps1") + $Tasks + '--offline')
    } else {
        # build-android.ps1 pins both paths. Keep the same per-project caches
        # when invoking the Gradle wrapper with a user-selected JDK or SDK.
        Push-Location "$root\android"
        try {
            $env:GRADLE_USER_HOME = "$root\android\.gradle\user-home"
            $env:ANDROID_USER_HOME = "$root\android\.gradle\android-home"
            Invoke-Checked '.\gradlew.bat' (@('--no-daemon') + $Tasks + '--offline')
        } finally { Pop-Location }
    }
}

function Initialize-Signing([hashtable]$Original) {
    $config = @{}
    foreach ($name in $signingVars) {
        if ($null -ne $Original[$name]) { $config[$name] = $Original[$name] }
    }
    if ($config.Count) {
        foreach ($name in $signingVars) {
            if ([string]::IsNullOrWhiteSpace($config[$name])) {
                throw "Incomplete release signing: missing $name"
            }
        }
        if (![IO.Path]::IsPathRooted($config.PANE_KEYSTORE_PATH)) {
            $config.PANE_KEYSTORE_PATH = Join-Path "$root\android" $config.PANE_KEYSTORE_PATH
        }
        if (!(Test-Path -LiteralPath $config.PANE_KEYSTORE_PATH -PathType Leaf)) { throw 'Missing PANE_KEYSTORE_PATH file' }
        return $config
    }
    # An empty config lets Gradle read its properties file. Null means unsigned.
    if (Test-Path -LiteralPath "$root\android\keystore.properties") { return $config }
    if (!$GenerateLocalKeystore) { return $null }

    $dir = "$root\build\release-signing"
    $key = "$dir\pane-local-release.p12"
    $props = "$dir\keystore.properties"
    $config.PANE_KEYSTORE_PATH = $key
    $config.PANE_KEY_ALIAS = 'pane-local-release'
    if ((Test-Path -LiteralPath $props) -or (Test-Path -LiteralPath $key)) {
        # Reuse the original identity for upgrades. Never replace a missing half.
        if (!(Test-Path -LiteralPath $props -PathType Leaf) -or !(Test-Path -LiteralPath $key -PathType Leaf)) {
            throw "Incomplete local signing pair in $dir. Restore it from backup."
        }
        $values = ConvertFrom-StringData (Get-Content -LiteralPath $props -Raw -Encoding ASCII)
        $config.PANE_KEYSTORE_PASSWORD = $values.storePassword
        $config.PANE_KEY_PASSWORD = $values.keyPassword
        $config.PANE_KEY_ALIAS = $values.keyAlias
    } else {
        [IO.Directory]::CreateDirectory($dir) | Out-Null
        $bytes = New-Object byte[] 32
        $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
        try { $rng.GetBytes($bytes) } finally { $rng.Dispose() }
        $config.PANE_KEY_PASSWORD = $config.PANE_KEYSTORE_PASSWORD = [Convert]::ToBase64String($bytes)
        # Only keytool receives the generated password. Keep it off argv and
        # out of this process's environment even if generation fails.
        $keytool = New-Object Diagnostics.Process
        try {
            $info = $keytool.StartInfo
            $info.FileName = "$jdk\bin\keytool.exe"
            $info.UseShellExecute = $false
            $info.CreateNoWindow = $true
            $info.EnvironmentVariables['PANE_LOCAL_PASSWORD'] = $config.PANE_KEYSTORE_PASSWORD
            $info.Arguments = '-genkeypair -noprompt -storetype PKCS12 -keystore "' + $key +
                '" -storepass:env PANE_LOCAL_PASSWORD -keypass:env PANE_LOCAL_PASSWORD -alias ' +
                $config.PANE_KEY_ALIAS + ' -keyalg RSA -keysize 3072 -validity 10000 -dname "CN=Pane Local Release"'
            if (!$keytool.Start()) { throw 'Failed to start keytool' }
            $keytool.WaitForExit()
            if ($keytool.ExitCode -ne 0) { throw "Failed to create local release key ($($keytool.ExitCode))" }
        } finally { $keytool.Dispose() }
        [IO.File]::WriteAllLines($props, [string[]]@(
            'storeFile=../build/release-signing/pane-local-release.p12'
            "storePassword=$($config.PANE_KEYSTORE_PASSWORD)"
            "keyAlias=$($config.PANE_KEY_ALIAS)"
            "keyPassword=$($config.PANE_KEY_PASSWORD)"
        ), [Text.Encoding]::ASCII)
        Write-Host "Back up the private signing key and password in $dir. Keep both out of releases."
    }
    return $config
}

function Test-ReleaseApk([string]$Apk, [bool]$Signed) {
    $gradleText = Get-Content -LiteralPath "$root\android\app\build.gradle.kts" -Raw
    if ($gradleText -notmatch '(?m)^\s*versionCode\s*=\s*(\d+)\b') {
        throw 'Missing versionCode in android/app/build.gradle.kts'
    }
    $expectedVersionCode = $Matches[1]
    $badging = Invoke-Checked "$tools\aapt2.exe" @('dump','badging',$Apk)
    foreach ($pattern in @(
        "^package: name='dev\.pane\.app' versionCode='$expectedVersionCode' versionName='$([regex]::Escape($Version))'"
        "^targetSdkVersion:'37'"
        "^uses-permission: name='android\.permission\.ACCESS_LOCAL_NETWORK'"
        "^uses-permission: name='android\.permission\.FOREGROUND_SERVICE_MEDIA_PLAYBACK'"
    )) {
        if (!($badging -cmatch $pattern)) { throw "APK missing $pattern" }
    }
    $xml = Invoke-Checked "$tools\aapt2.exe" @('dump','xmltree',$Apk,'--file','AndroidManifest.xml')
    if (($badging + $xml) -match 'BIND_VPN_SERVICE|application-debuggable|android:debuggable.*(true|0xffffffff)') {
        throw 'Unexpected VPN binding or debuggable release'
    }
    if ($Signed) { Invoke-Checked "$tools\apksigner.bat" @('verify','--verbose',$Apk) }
    Write-Host "PASS release manifest dev.pane.app $Version target 37"
}

# Ask the Windows loader to decode the icon and locate the resources.
if (!('PaneReleaseResources' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class PaneReleaseResources {
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode)]
    static extern IntPtr LoadLibraryEx(string file, IntPtr reserved, uint flags);
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode)]
    static extern IntPtr FindResource(IntPtr module, IntPtr name, IntPtr type);
    [DllImport("kernel32.dll")]
    static extern bool FreeLibrary(IntPtr module);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)]
    static extern IntPtr LoadImage(IntPtr module, IntPtr name, uint type, int w, int h, uint flags);
    [DllImport("user32.dll")]
    static extern bool DestroyIcon(IntPtr icon);
    public static void Check(string path) {
        IntPtr module = LoadLibraryEx(path, IntPtr.Zero, 2);
        if (module == IntPtr.Zero) throw new Exception("Cannot load " + path);
        try {
            foreach (int type in new int[] {14, 16, 24})
                if (FindResource(module, (IntPtr)1, (IntPtr)type) == IntPtr.Zero)
                    throw new Exception("Missing PE resource " + type + " in " + path);
            foreach (int size in new int[] {32, 256}) {
                IntPtr icon = LoadImage(module, (IntPtr)1, 1, size, size, 0);
                if (icon == IntPtr.Zero) throw new Exception("Cannot load icon from " + path);
                DestroyIcon(icon);
            }
        } finally { FreeLibrary(module); }
    }
}
'@
}

function Test-WindowsBinary([string]$Exe, [string]$Name, [string]$Description, [string]$Original, [bool]$Gui) {
    if ($Gui) {
        $reader = [IO.BinaryReader]::new([IO.File]::OpenRead($Exe))
        try {
            $reader.BaseStream.Position = 0x3C
            $pe = $reader.ReadInt32()
            $reader.BaseStream.Position = $pe + 24 + 68
            if ($reader.ReadUInt16() -ne 2) { throw "Expected Windows GUI subsystem 2 in $Exe" }
        } finally { $reader.Dispose() }
    }
    [PaneReleaseResources]::Check($Exe)
    $info = [Diagnostics.FileVersionInfo]::GetVersionInfo($Exe)
    $numeric = ([version]($Version.Split('-')[0])).ToString(3) + '.0'
    if ($info.ProductName -cne 'Pane' -or $info.ProductVersion -cne $Version -or $info.FileVersion -cne $numeric -or
        $info.FileDescription -cne $Description -or $info.OriginalFilename -cne $Original -or $info.InternalName -cne $Name) {
        throw "Unexpected VS_VERSIONINFO in $Exe ($info)"
    }
    $identity = Invoke-Checked $Exe @('--version')
    if ($identity -cne "$Name $Version ($shortSha)") { throw "Unexpected version from $Name ($identity)" }
    $help = Invoke-Checked $Exe @('--help')
    if ($Name -eq 'pane-setup' -and !($help -match '--uninstall')) { throw 'Missing setup help' }
    Write-Host "PASS $identity PE resources, --version and --help"
}

function Test-SetupPayload([string]$Exe, [string]$Bundle) {
    # TestReleaseInstall uses t.TempDir, a memory registry and a fake stopper.
    $saved = @{}
    foreach ($key in 'TEMP','TMP','GOTMPDIR','PANE_TEST_SETUP','PANE_TEST_IDENTITY','PANE_TEST_BUNDLE') {
        $saved[$key] = [Environment]::GetEnvironmentVariable($key,'Process')
    }
    try {
        $env:TEMP = $env:TMP = $env:GOTMPDIR = $stage
        $env:PANE_TEST_SETUP = $Exe
        $env:PANE_TEST_BUNDLE = $Bundle
        $env:PANE_TEST_IDENTITY = "pane-desktop $Version ($shortSha)"
        $log = Invoke-Checked "$go\go.exe" @('test','-mod=readonly','-count=1','-v','-run','^TestReleaseInstall$','./cmd/pane-setup')
        if (!($log -cmatch '^--- PASS: TestReleaseInstall ')) { throw 'Missing isolated setup test' }
        Write-Host "PASS isolated $Bundle silent installation, lean uninstaller and $env:PANE_TEST_IDENTITY"
    } finally {
        foreach ($key in $saved.Keys) { [Environment]::SetEnvironmentVariable($key, $saved[$key], 'Process') }
    }
}

function New-SetupInstaller([string]$Exe, [string]$Payload, [string]$Bundle) {
    $output = [IO.File]::Open($Exe, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write)
    try {
        foreach ($path in "$stage\pane-setup.exe",$Payload) {
            $inputFile = [IO.File]::OpenRead($path)
            try { $inputFile.CopyTo($output) } finally { $inputFile.Dispose() }
        }
    } finally { $output.Dispose() }
    Test-WindowsBinary $Exe 'pane-setup' 'Pane Setup' 'Pane-Setup.exe' $true
    Test-SetupPayload $Exe $Bundle
}

function Build-Installers {
    Copy-Item -LiteralPath "$root\README.md","$root\README_EN.md","$root\docs\p6\SIGNALING-SELF-HOST.md" -Destination $windows
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [IO.Compression.ZipFile]::CreateFromDirectory($windows, "$stage\$zipName")
    New-SetupInstaller "$stage\$setupName" "$stage\$zipName" 'slim'

    # Give the ZIP entries explicit forward slashes on Windows PowerShell 5.1.
    $fullZip = "$stage\full-payload.zip"
    $archive = [IO.Compression.ZipFile]::Open($fullZip, [IO.Compression.ZipArchiveMode]::Create)
    $bundle = 'full'
    try {
        foreach ($file in Get-ChildItem -LiteralPath $windows -File) {
            [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file.FullName, $file.Name) | Out-Null
        }
        foreach ($tool in 'ffmpeg.exe','ffprobe.exe') {
            [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, "$media\$tool", "ffmpeg/bin/$tool") | Out-Null
        }
        $license = Join-Path (Split-Path -Parent $media) 'LICENSE'
        if (Test-Path -LiteralPath $license -PathType Leaf) {
            [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $license, 'ffmpeg/LICENSE') | Out-Null
            $bundle = 'full-license'
        }
    } finally { $archive.Dispose() }
    New-SetupInstaller "$stage\$fullSetupName" $fullZip $bundle
}

function Build-Binaries {
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $flags = "-s -w -X pane/daemon/internal/version.Version=$Version -X pane/daemon/internal/version.Commit=$shortSha"
    $buildArgs = @('build','-mod=readonly','-trimpath','-buildvcs=false')
    $originals = @{}
    Push-Location "$root\daemon"
    try {
        foreach ($spec in @(
            'pane-desktop|Pane Desktop|Pane.exe',
            'paned|Pane Daemon|paned.exe',
            'panectl|Pane CLI|panectl.exe',
            'pane-signal|Pane Signal Relay|pane-signal.exe',
            'pane-setup|Pane Setup|Pane-Setup.exe'
        )) {
            $name,$description,$original = $spec.Split('|')
            if ($Version -cne '1.2.1') {
                $object = "$root\daemon\cmd\$name\resource_windows_amd64.syso"
                $originals[$object] = [IO.File]::ReadAllBytes($object)
                Invoke-Checked "$go\go.exe" @('run','-mod=readonly','./cmd/pane-resgen','-version',$Version,
                    '-out',$object,'-ico','internal/desktop/pane.ico','-desc',$description,'-internal',$name,'-original',$original)
            }
            $exe = "$windows\$original"
            $ld = $flags
            $gui = $name -in 'pane-desktop','pane-setup'
            if ($gui) { $ld += ' -H=windowsgui' }
            if ($name -eq 'pane-setup') { $exe = "$stage\pane-setup.exe" }
            Invoke-Checked "$go\go.exe" ($buildArgs + @("-ldflags=$ld",'-o',$exe,"./cmd/$name"))
            Test-WindowsBinary $exe $name $description $original $gui
        }
        Build-Installers
        $env:GOOS = 'linux'
        Invoke-Checked "$go\go.exe" ($buildArgs + @("-ldflags=$flags",'-o',"$stage\$linuxName",'./cmd/pane-signal'))
    } finally {
        $env:GOOS = 'windows'
        Pop-Location
        foreach ($object in $originals.Keys) { [IO.File]::WriteAllBytes($object, $originals[$object]) }
    }
}

function Write-Checksums([string[]]$Names) {
    $gradle = Invoke-Android @('--version') | Where-Object { $_ -cmatch '^Gradle \d' }
    if (!$gradle) { throw 'Missing Gradle version' }
    $manifest = @(
        "# Pane $Version"
        "# git $commit"
        "# $(Invoke-Checked "$go\go.exe" @('version')) CGO_ENABLED=0"
        "# $(Invoke-Checked "$media\ffmpeg.exe" @('-version') | Select-Object -First 1)"
        "# $(Invoke-Checked "$media\ffprobe.exe" @('-version') | Select-Object -First 1)"
        "# $(Invoke-Checked "$jdk\bin\javac.exe" @('-version')) / $gradle"
        "# Android target 37 / Build Tools 36.0.0 / $(Invoke-Checked "$tools\aapt2.exe" @('version')) / apksigner $(Invoke-Checked "$tools\apksigner.bat" @('version'))"
        foreach ($name in $Names) {
            $file = Get-Item -LiteralPath "$stage\$name"
            if (!$file.Length) { throw "Empty artifact $name" }
            "# $name $($file.Length) bytes"
            "$((Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant())  $name"
        }
    )
    [IO.File]::WriteAllLines("$stage\SHA256SUMS.txt", [string[]]$manifest, [Text.Encoding]::ASCII)
    $manifest
}

# Emit one candidate per directory so multiple PATH matches stay in search order.
$go = Resolve-ToolDirectory @(
    $env:PANE_GO_BIN
    Get-PathDirectory 'go.exe'
    'D:\Agent\Tools\go\bin'
) @('go.exe')
$media = Resolve-ToolDirectory @(
    $env:PANE_FFMPEG_BIN
    Get-PathDirectory 'ffmpeg.exe'
    'D:\Agent\Tools\ffmpeg\bin'
) @('ffmpeg.exe','ffprobe.exe')
$jdk = Resolve-ToolDirectory @(
    $env:JAVA_HOME
    Get-PathDirectory 'javac.exe' | Split-Path -Parent
    $defaultJdk
) @('bin\java.exe','bin\javac.exe','bin\keytool.exe')
$sdk = Resolve-ToolDirectory @(
    $env:ANDROID_HOME
    $env:ANDROID_SDK_ROOT
    Get-PathDirectory 'adb.exe' | Split-Path -Parent
    $defaultSdk
) @(
    'platforms\android-37.0\android.jar','build-tools\36.0.0\aapt2.exe','build-tools\36.0.0\apksigner.bat')
$tools = "$sdk\build-tools\36.0.0"
$previous = @{}
foreach ($name in $signingVars + @('PATH','GOFLAGS','GOOS','GOARCH','CGO_ENABLED','GOTOOLCHAIN','GOPROXY',
    'JAVA_HOME','ANDROID_HOME','ANDROID_SDK_ROOT','GRADLE_USER_HOME','ANDROID_USER_HOME','FFREPORT')) {
    $previous[$name] = [Environment]::GetEnvironmentVariable($name,'Process')
}
$stage = Join-Path ([IO.Path]::GetTempPath()) ('pane-' + [Guid]::NewGuid().ToString('N'))
$windows = "$stage\windows"
$setupName = "Pane-Setup-v$Version-windows-amd64.exe"
$fullSetupName = "Pane-Setup-v$Version-windows-amd64-full.exe"
$zipName = "pane-windows-amd64-v$Version.zip"
$linuxName = "pane-signal-linux-amd64-v$Version"
New-Item -ItemType Directory -Path $stage | Out-Null
try {
    # Strip even caller-supplied credentials before launching any tools.
    # The outer finally restores the caller's environment on every exit.
    foreach ($name in $signingVars) {
        [Environment]::SetEnvironmentVariable($name, $null, 'Process')
    }
    $env:PATH = "$go;$media;$jdk\bin;$env:PATH"
    $env:GOFLAGS = '-mod=readonly'
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    $env:GOTOOLCHAIN = 'local'
    $env:GOPROXY = 'off'
    $env:FFREPORT = $null
    $env:JAVA_HOME = $jdk
    $env:ANDROID_HOME = $env:ANDROID_SDK_ROOT = $sdk
    $commit = Invoke-Checked 'git.exe' @('-C',$root,'rev-parse','--verify','HEAD')
    $shortSha = Invoke-Checked 'git.exe' @('-C',$root,'rev-parse','--short','HEAD')
    $signing = Initialize-Signing $previous
    $signed = $null -ne $signing

    if (!$SkipTests) {
        Push-Location "$root\daemon"
        try {
            Invoke-Checked "$go\go.exe" @('vet','./...')
            Invoke-Checked "$go\go.exe" @('test','-count=1','./...')
        } finally { Pop-Location }
        Invoke-Android @('testDebugUnitTest','lintDebug')
    }
    [IO.Directory]::CreateDirectory($windows) | Out-Null
    Build-Binaries
    try {
        if ($signed) {
            foreach ($name in $signing.Keys) {
                [Environment]::SetEnvironmentVariable($name, $signing[$name], 'Process')
            }
        }
        Invoke-Android @('assembleRelease',"-PpaneReleaseVersion=$Version")
    } finally {
        foreach ($name in $signingVars) {
            [Environment]::SetEnvironmentVariable($name, $null, 'Process')
        }
    }
    $suffix = if ($signed) { '' } else { '-unsigned' }
    $apkName = "pane-v$Version-release$suffix.apk"
    Copy-Item -LiteralPath "$root\android\app\build\outputs\apk\release\app-release$suffix.apk" -Destination "$stage\$apkName"
    Test-ReleaseApk "$stage\$apkName" $signed
    $artifacts = @($fullSetupName,$setupName,$zipName,$apkName,$linuxName)
    Write-Checksums $artifacts

    [IO.Directory]::CreateDirectory($OutputDir) | Out-Null
    foreach ($name in $artifacts + 'SHA256SUMS.txt') {
        Copy-Item -LiteralPath "$stage\$name" -Destination "$OutputDir\$name" -Force
    }
    Write-Host "Release written to $OutputDir"
} finally {
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
    }
    [IO.Directory]::Delete($stage, $true)
}
