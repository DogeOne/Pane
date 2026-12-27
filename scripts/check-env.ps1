[CmdletBinding()]
param([switch]$Json)

$ErrorActionPreference = 'Stop'
$jdkRoot = 'D:\Program Files\Java\jdk-17.0.4'
$sdkRoot = 'D:\Android\Sdk'

# Only emit allowlisted fields. Never forward process output, device IDs, paths or errors.
function Get-ToolHealth {
    param([string]$Name, [string]$Arguments, [string]$Pattern, [string]$Root)
    $result = [ordered]@{ status = 'missing'; version = $null }
    if ($Root) {
        $exe = [IO.Path]::Combine($Root, "$Name.exe")
        if (![IO.File]::Exists($exe)) { return $result }
    } else {
        $app = Get-Command "$Name.exe" -CommandType Application -ErrorAction SilentlyContinue |
            Select-Object -First 1
        if (!$app) { return $result }
        $exe = $app.Source
    }

    # A WinGet link can resolve in Get-Command even when CreateProcess fails.
    $result.status = 'broken'
    $process = New-Object Diagnostics.Process
    try {
        $info = $process.StartInfo
        $info.FileName = $exe
        $info.Arguments = $Arguments
        $info.UseShellExecute = $false
        $info.CreateNoWindow = $true
        $info.RedirectStandardOutput = $true
        $info.RedirectStandardError = $true
        $info.EnvironmentVariables['GOTOOLCHAIN'] = 'local'
        $info.EnvironmentVariables.Remove('FFREPORT')
        if (!$process.Start()) { return $result }
        $stdout = $process.StandardOutput.ReadToEndAsync()
        $stderr = $process.StandardError.ReadToEndAsync()
        if (!$process.WaitForExit(8000)) {
            $process.Kill()
            $result.status = 'timeout'
        } elseif ($process.ExitCode -eq 0 -and $stdout.Wait(1000) -and $stderr.Wait(1000)) {
            $output = $stdout.Result + [Environment]::NewLine + $stderr.Result
            if ($output -cmatch $Pattern) {
                $result.status = 'ok'
                $result.version = $Matches[1]
                if ($Name -eq 'nvidia-smi') { $result.model = $Matches[2] }
            }
        }
    } catch {
        $result.status = 'broken'
    } finally {
        $process.Dispose()
    }
    return $result
}

function Get-LocationLabel([string]$Path, [string]$Known) {
    if (!$Path) { return 'unset' }
    if ($Path.TrimEnd('\') -eq $Known) { return 'known' }
    return 'other'
}

function Get-JdkInfo([string]$Root) {
    $label = Get-LocationLabel $Root $jdkRoot
    if (!$Root) { return @{ location = $label } }
    $bin = [IO.Path]::Combine($Root, 'bin')
    return [ordered]@{
        location = $label
        java = Get-ToolHealth java '-version' $javaPattern $bin
        javac = Get-ToolHealth javac '-version' $javacPattern $bin
    }
}

function Get-SdkInfo([string]$Root) {
    $label = Get-LocationLabel $Root $sdkRoot
    if (!$Root) { return @{ location = $label } }
    $sdk = [ordered]@{ location = $label; exists = [IO.Directory]::Exists($Root) }
    foreach ($folder in 'platforms','build-tools','cmdline-tools','ndk') {
        $dir = [IO.Path]::Combine($Root, $folder)
        $sdk[$folder] = @(Get-ChildItem -LiteralPath $dir -Directory -ErrorAction SilentlyContinue |
            Where-Object { $_.Name -match '^(latest|(android-)?[0-9]+(\.[0-9]+)*(-rc[0-9]+)?)$' } |
            Select-Object -ExpandProperty Name | Sort-Object)
    }
    $sdk['platform-tools'] = Get-ToolHealth adb 'version' $adbPattern ([IO.Path]::Combine($Root, 'platform-tools'))
    $metadata = [IO.Path]::Combine($Root, 'cmdline-tools', 'latest', 'source.properties')
    $sdk.cmdlineRevision = $null
    foreach ($line in (Get-Content -LiteralPath $metadata -ErrorAction SilentlyContinue)) {
        if ($line -match '^Pkg.Revision\s*=\s*([0-9.]+)$') { $sdk.cmdlineRevision = $Matches[1] }
    }
    return $sdk
}

# Read host:devices from an existing local ADB server. "adb devices" can start
# a server, generate keys, or restart a mismatched server. Do none of those.
function Read-AdbText($Stream, [int]$Length) {
    $buffer = New-Object byte[] $Length
    $pos = 0
    while ($pos -lt $Length) {
        $n = $Stream.Read($buffer, $pos, $Length - $pos)
        if (!$n) { throw 'ADB ended the response early' }
        $pos += $n
    }
    return [Text.Encoding]::ASCII.GetString($buffer)
}

function Get-AdbDevices {
    $client = New-Object Net.Sockets.TcpClient
    try {
        if (!$client.ConnectAsync('127.0.0.1',5037).Wait(1500)) { throw 'timeout' }
        $stream = $client.GetStream()
        $stream.ReadTimeout = 1500
        $stream.WriteTimeout = 1500
        $query = [Text.Encoding]::ASCII.GetBytes('000Chost:devices')
        $stream.Write($query,0,$query.Length)
        if ((Read-AdbText $stream 4) -cne 'OKAY') { throw 'query failed' }
        $length = [Convert]::ToInt32((Read-AdbText $stream 4),16)
        $rows = @((Read-AdbText $stream $length) -split '\r?\n' | Where-Object { $_ })
        return @{ status = 'queried'; listed = $rows.Count; online = @($rows -match '\tdevice$').Count }
    } catch {
        return @{ status = 'unverified'; listed = $null; online = $null }
    } finally {
        $client.Dispose()
    }
}

function Get-MediaTool([string]$Name) {
    $tool = Get-ToolHealth $Name '-version' "(?m)^$Name version ([A-Za-z0-9._+-]+)\s"
    $link = [IO.Path]::Combine($env:LOCALAPPDATA,'Microsoft','WinGet','Links',"$Name.exe")
    $item = Get-Item -LiteralPath $link -Force -ErrorAction SilentlyContinue
    $tool.winGetLink = 'absent'
    if ($item -and $item.Target) {
        $tool.winGetLink = 'target_present'
        if (![IO.File]::Exists($item.Target[0])) { $tool.winGetLink = 'target_missing' }
    }
    # Presence only. Do not execute other products' private binaries.
    $bundles = [ordered]@{
        FlyingMouse = 'D:\Program Files\FlyingMouse Format\resources\ffmpeg'
        JiJiDown = 'D:\Program Files\JiJiDown\OrderEXE'
    }
    $tool.bundledCandidates = @(foreach ($key in $bundles.Keys) {
        if ([IO.File]::Exists([IO.Path]::Combine($bundles[$key],"$Name.exe"))) { $key }
    })
    return $tool
}

$javaPattern = '(?m)^(?:java|openjdk) version "([0-9._+-]+)"'
$javacPattern = '(?m)^javac ([0-9._+-]+)\s'
$adbPattern = '(?m)^Version ([0-9.]+)(?:-|\s)'
$windows = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
$gpu = Get-ToolHealth nvidia-smi '--query-gpu=driver_version,name --format=csv,noheader' '(?m)^([0-9.]+), ([A-Za-z0-9 _.-]+)\r?$'
$gpu.nvenc = 'unverified'
$ffmpeg = Get-MediaTool ffmpeg
if ($ffmpeg.status -eq 'ok') {
    $encoder = Get-ToolHealth ffmpeg '-hide_banner -encoders' '(?m)^\s*V\S+\s+(h264_nvenc|hevc_nvenc|av1_nvenc)\s'
    if ($encoder.status -eq 'ok') { $gpu.nvenc = 'encoder_listed_runtime_unverified' }
}
$report = [ordered]@{
    os = @{ windowsBuild = "$($windows.CurrentBuild).$($windows.UBR)"; release = $windows.DisplayVersion }
    powershell = $PSVersionTable.PSVersion.ToString()
    git = Get-ToolHealth git '--version' '(?m)^git version ([0-9.]+(?:rc\d+\.)?(?:windows\.[0-9]+)?)\s'
    jdk = [ordered]@{
        JAVA_HOME = Get-JdkInfo $env:JAVA_HOME
        path = @{ java = Get-ToolHealth java '-version' $javaPattern; javac = Get-ToolHealth javac '-version' $javacPattern }
        known = Get-JdkInfo $jdkRoot
    }
    androidSdk = [ordered]@{
        ANDROID_HOME = Get-SdkInfo $env:ANDROID_HOME
        ANDROID_SDK_ROOT = Get-SdkInfo $env:ANDROID_SDK_ROOT
        known = Get-SdkInfo $sdkRoot
    }
    go = Get-ToolHealth go 'version' '(?m)^go version go([0-9.]+(?:rc[0-9]+)?)\s'
    ffmpeg = $ffmpeg
    ffprobe = Get-MediaTool ffprobe
    gpu = $gpu
    adb = @{ path = Get-ToolHealth adb 'version' $adbPattern; devices = Get-AdbDevices }
    codex = Get-ToolHealth codex '--version' '(?m)^codex-cli ([0-9.]+)\s'
    antigravity = Get-ToolHealth agy '--version' '(?m)^([0-9.]+)\s'
}
if ($Json) { $report | ConvertTo-Json -Depth 8 -Compress }
else { $report | ConvertTo-Json -Depth 8 }
