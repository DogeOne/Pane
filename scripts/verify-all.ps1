# Windows PowerShell 5.1. Run from a checkout with the portable Windows toolchain.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2.0
$root = Split-Path -Parent $PSScriptRoot
$build = Join-Path $root 'build'
$jdk = 'D:\Program Files\Java\jdk-17.0.4'
$sdk = 'D:\Android\Sdk'
$tools = "$sdk\build-tools\36.0.0"
$go = 'D:\Agent\Tools\go\bin'
$media = 'D:\Agent\Tools\ffmpeg\bin'
$previous = @{}
$results = [Collections.Generic.List[string]]::new()

# Windows PowerShell turns redirected native stderr (including --help) into
# ErrorRecords. Check the process exit status, retaining both streams on failure.
function Invoke-Checked([string]$Program, [string[]]$Arguments) {
    $exe = Get-Command $Program -CommandType Application -ErrorAction Stop | Select-Object -First 1
    $ErrorActionPreference = 'Continue'
    $lines = @(& $exe.Source @Arguments 2>&1 | ForEach-Object { $_.ToString() })
    if ($LASTEXITCODE -ne 0) {
        throw ("Failed ($LASTEXITCODE) $Program $Arguments" + [Environment]::NewLine + ($lines -join [Environment]::NewLine))
    }
    $lines
}

function Invoke-PaneScript([string]$Name, [string[]]$Tasks) {
    $options = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', "$PSScriptRoot\$Name.ps1")
    try {
        if ($Name -like '*build-android') { $env:TEMP = $env:TMP = $androidTemp }
        Invoke-Checked "$PSHOME\powershell.exe" ($options + $Tasks)
    } finally {
        $env:TEMP = $env:TMP = $temp
    }
}

function Test-GoResults([string[]]$Lines) {
    # A successful package exit alone can mean that a filter ran zero tests.
    $packages = @{}
    $passed = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    foreach ($line in $Lines) {
        if (!$line.StartsWith('{')) { Write-Host $line; continue }
        $event = $line | ConvertFrom-Json
        if ($event.Action -cne 'pass') { continue }
        if ($event.PSObject.Properties['Test']) {
            $packages[$event.Package] = $true
            [void]$passed.Add("$($event.Package)/$($event.Test)")
        } else {
            if (!$packages.ContainsKey($event.Package)) { throw "No passing tests in $($event.Package)" }
            Write-Host "PASS $($event.Package) $($event.Elapsed)s"
        }
    }
    foreach ($test in 'crypto/TestSharedVectorsPairingSecret','pairing/TestSharedVectorsPairingProof',
                       'server/TestSharedVectors','server/TestSharedVectors/RFC8785','server/TestSharedVectors/A1',
                       'server/TestSharedVectors/Idempotency','server/TestSharedVectors/Media') {
        if (!$passed.Contains("pane/daemon/internal/$test")) { throw "Missing passing Go vector test: $test" }
        Write-Host "PASS $test"
    }
    if ($packages.Count -lt 22) { throw "Expected at least 22 tested Go packages, got $($packages.Count)" }
    return $packages.Count
}

function Test-WindowsGuiSubsystem([string]$Exe) {
    $bytes = [IO.File]::ReadAllBytes($Exe)
    if ($bytes.Length -lt 0x100 -or $bytes[0] -ne 0x4D -or $bytes[1] -ne 0x5A) { throw "Invalid PE header in $Exe" }
    $pe = [BitConverter]::ToInt32($bytes, 0x3C)
    if ($pe -le 0 -or $pe + 94 -gt $bytes.Length) { throw "Invalid PE offset in $Exe" }
    $subsystem = [BitConverter]::ToUInt16($bytes, $pe + 24 + 68)
    if ($subsystem -ne 2) { throw "Expected Windows GUI subsystem (2) for $Exe, got $subsystem" }
}

function Get-ToolVersion([string]$Program, [string]$Option, [string]$Pattern) {
    $output = Invoke-Checked $Program @($Option)
    foreach ($line in $output) {
        if ($line -cmatch $Pattern) { return $Matches[1] }
    }
    throw "Unrecognized version from $Program"
}

function Test-PaneApk([string]$Apk) {
    Invoke-Checked "$tools\apksigner.bat" @('verify', $Apk) | Out-Null
    $badging = Invoke-Checked "$tools\aapt2.exe" @('dump', 'badging', $Apk)
    foreach ($pattern in @(
        "^package: name='dev\.pane\.app'",
        "^targetSdkVersion:'37'",
        "^uses-permission: name='android\.permission\.ACCESS_LOCAL_NETWORK'",
        "^uses-permission: name='android\.permission\.FOREGROUND_SERVICE_MEDIA_PLAYBACK'"
    )) {
        if (!($badging -cmatch $pattern)) { throw "APK missing $pattern" }
    }
    # A VPN service can bind the permission on a component, outside uses-permission.
    $xml = Invoke-Checked "$tools\aapt2.exe" @('dump', 'xmltree', $Apk, '--file', 'AndroidManifest.xml')
    if (($badging + $xml) -match 'BIND_VPN_SERVICE') { throw 'Unexpected VPN binding' }
    Write-Output 'PASS signed dev.pane.app target 37, ACCESS_LOCAL_NETWORK, FOREGROUND_SERVICE_MEDIA_PLAYBACK, no BIND_VPN_SERVICE'
}

function Test-AndroidResults {
    $suites = Get-ChildItem "$root\android\app\build\test-results\testDebugUnitTest" -Filter 'TEST-*.xml' -File
    $total = 0
    $names = foreach ($file in $suites) {
        $suite = ([xml](Get-Content -LiteralPath $file.FullName -Encoding UTF8 -Raw)).testsuite
        if ([int]$suite.errors -or [int]$suite.failures -or [int]$suite.skipped) { throw "Incomplete suite $($suite.name)" }
        if ([int]$suite.tests -gt 0) {
            $total += [int]$suite.tests
            $suite.name
        }
    }
    foreach ($test in 'SharedVectorsTest','SharedLedgerVectorsTest') {
        if ($names -cnotcontains "dev.pane.app.$test") { throw "No passing results for $test" }
    }
    Write-Output "PASS $total JVM tests including SharedVectorsTest and SharedLedgerVectorsTest"
}

function Invoke-Verification {
    Write-Output '[1/6] Protocol and environment audit'
    Invoke-PaneScript 'verify-protocol'
    foreach ($path in 'build/', 'build/SHA256SUMS.txt') {
        Invoke-Checked 'git.exe' @('check-ignore', '-q', '--', $path)
    }
    $results.Add('Protocol schemas, tool audit and ignored output')

    Write-Output '[2/6] Android wrapper self-test'
    Invoke-PaneScript 'test-build-android'
    $results.Add('Android wrapper options and error propagation')

    Write-Output '[3/6] Go vet and uncached tests'
    Push-Location "$root\daemon"
    try {
        $env:GOFLAGS = '-mod=readonly'
        Invoke-Checked "$go\go.exe" @('vet','./...')
        $tests = Invoke-Checked "$go\go.exe" @('test','-count=1','-json','./...')
        $count = Test-GoResults $tests
    } finally { Pop-Location }
    $results.Add("Go vet and $count packages including shared v1 vectors")

    Write-Output '[4/6] Android JVM tests, lint, debug APK and manifest'
    $log = Invoke-PaneScript 'build-android' @('testDebugUnitTest','lintDebug','assembleDebug','--rerun-tasks')
    $log -match '^(BUILD SUCCESSFUL|.*Shared(Ledger)?VectorsTest > |Deprecated Gradle features)'
    Test-AndroidResults
    $lint = [xml](Get-Content "$root\android\app\build\reports\lint-results-debug.xml" -Raw -Encoding UTF8)
    $warnings = $lint.SelectNodes("/issues/issue[@severity='Warning']").Count
    Write-Output "PASS lintDebug ($warnings warnings, see android/app/build/reports/lint-results-debug.html)"
    $apk = "$root\android\app\build\outputs\apk\debug\app-debug.apk"
    Test-PaneApk $apk
    $results.Add('Android JVM, lint, signature and permissions')

    Write-Output '[5/6] Windows tools, smoke tests and Android package'
    [IO.Directory]::CreateDirectory($build) | Out-Null
    Push-Location "$root\daemon"
    try {
        foreach ($name in 'paned','panectl') {
            $exe = "$build\$name.exe"
            Invoke-Checked "$go\go.exe" @('build','-mod=readonly','-trimpath','-buildvcs=false','-o',$exe,"./cmd/$name")
            Invoke-Checked $exe @('--help') | Out-Null
            Write-Output "PASS $name.exe --help exit 0"
        }
        $desktopExe = "$build\pane-desktop.exe"
        Invoke-Checked "$go\go.exe" @('build','-mod=readonly','-trimpath','-buildvcs=false','-ldflags=-H=windowsgui','-o',$desktopExe,'./cmd/pane-desktop')
        Test-WindowsGuiSubsystem $desktopExe
        Invoke-Checked $desktopExe @('--version') | Out-Null
        Invoke-Checked $desktopExe @('--help') | Out-Null
        Write-Output 'PASS pane-desktop.exe (PE subsystem=2 Windows GUI) --version & --help exit 0'
    } finally { Pop-Location }
    Copy-Item -LiteralPath $apk -Destination "$build\pane-debug.apk" -Force
    if ((Get-FileHash -LiteralPath $apk).Hash -ne (Get-FileHash -LiteralPath "$build\pane-debug.apk").Hash) {
        throw 'APK copy mismatch'
    }
    $results.Add('pane-desktop.exe, paned.exe, panectl.exe and pane-debug.apk')

    Write-Output '[6/6] Build provenance and SHA-256'
    $commit = Invoke-Checked 'git.exe' @('rev-parse','--verify','HEAD')
    $gradle = Invoke-PaneScript 'build-android' @('--version') | Where-Object { $_ -cmatch '^Gradle \d' }
    if (!$gradle) { throw 'Missing Gradle version' }
    $manifest = @(
        "# git $commit"
        "# Go $(Get-ToolVersion "$go\go.exe" version '^go version go(.+)$') CGO_ENABLED=0 GOTOOLCHAIN=local"
        "# FFmpeg $(Get-ToolVersion "$media\ffmpeg.exe" '-version' '^ffmpeg version (\S+)')"
        "# FFprobe $(Get-ToolVersion "$media\ffprobe.exe" '-version' '^ffprobe version (\S+)')"
        "# JDK $(Get-ToolVersion "$jdk\bin\javac.exe" '-version' '^javac (\S+)') / $gradle"
        "# Android target 37 / Build Tools 36.0.0 / aapt2 $(Get-ToolVersion "$tools\aapt2.exe" version '^Android Asset Packaging Tool .* (\S+)$') / apksigner $(Get-ToolVersion "$tools\apksigner.bat" version '^(\d+\.\S+)$')"
        foreach ($name in 'pane-desktop.exe','paned.exe','panectl.exe','pane-debug.apk') {
            $file = Get-Item -LiteralPath "$build\$name"
            if ($file.Length -eq 0) { throw "Empty artifact $name" }
            "# $name $($file.Length) bytes"
            "$((Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant())  $name"
        }
    )
    [IO.File]::WriteAllLines("$build\SHA256SUMS.txt", [string[]]$manifest, [Text.Encoding]::ASCII)
    $manifest
    $results.Add('SHA256SUMS.txt with sizes, commit and tool versions')
}

# Honour a private caller override, otherwise stay below the ignored build tree.
$parent = "$build\.tmp"
if ($env:TEMP -and [IO.Path]::IsPathRooted($env:TEMP) -and
    $env:TEMP.TrimEnd('\') -notin @("$env:LOCALAPPDATA\Temp", "$env:SystemRoot\Temp",
        [Environment]::GetEnvironmentVariable('TEMP','User'), [Environment]::GetEnvironmentVariable('TEMP','Machine'))) {
    $parent = $env:TEMP
}
$leaf = 'p' + [Guid]::NewGuid().ToString('N').Substring(0,4)
$temp = Join-Path $parent $leaf
New-Item -ItemType Directory -Path $temp | Out-Null
$androidTemp = $temp
Push-Location $root
try {
    # Robolectric appends the test name and SQLite needs room for its journal.
    # Give only Android a shorter root when the caller's private path is long.
    if ($temp.Length -gt 95) {
        $shortRoot = "$build\.t"
        $createdRoot = !(Test-Path -LiteralPath $shortRoot)
        $short = Join-Path $shortRoot $leaf
        New-Item -ItemType Directory -Path $short | Out-Null
        $androidTemp = $short
    }
    foreach ($name in 'TEMP','TMP','GOTMPDIR','GOCACHE','CGO_ENABLED','GOTOOLCHAIN','GOFLAGS','PATH','JAVA_HOME',
                       'ANDROID_HOME','ANDROID_SDK_ROOT','FFREPORT') {
        $previous[$name] = [Environment]::GetEnvironmentVariable($name,'Process')
    }
    $env:TEMP = $env:TMP = $env:GOTMPDIR = $temp
    $env:GOCACHE = "$temp\go-cache"
    $env:CGO_ENABLED = '0'
    $env:GOTOOLCHAIN = 'local'
    $env:JAVA_HOME = $jdk
    $env:ANDROID_HOME = $env:ANDROID_SDK_ROOT = $sdk
    $env:PATH = "$go;$media;$jdk\bin;$env:PATH"
    $env:FFREPORT = $null
    Invoke-Verification
} finally {
    Pop-Location
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name,$previous[$name],'Process')
    }
    # Never delete the caller's root or another run's temporary files.
    try {
        if ($androidTemp -ne $temp) {
            [IO.Directory]::Delete($androidTemp,$true)
            if ($createdRoot -and !(Get-ChildItem -LiteralPath $shortRoot -Force)) {
                [IO.Directory]::Delete($shortRoot)
            }
        }
    } finally {
        [IO.Directory]::Delete($temp,$true)
    }
}

Write-Output ''
Write-Output 'Stage  Result  Verification'
for ($i=0; $i -lt $results.Count; $i++) {
    Write-Output ('  {0}    PASS    {1}' -f ($i+1),$results[$i])
}
