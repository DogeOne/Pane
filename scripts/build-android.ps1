# Windows PowerShell 5.1. Keep the caller's toolchain intact even when invoked with &.
$ErrorActionPreference = 'Stop'
$tasks = $args
if (!$tasks.Count) { $tasks = @('testDebugUnitTest', 'assembleDebug') }

$jdk = 'D:\Program Files\Java\jdk-17.0.4'
$sdk = 'D:\Android\Sdk'
$project = (Resolve-Path "$PSScriptRoot\..\android").Path
foreach ($file in @(
    "$jdk\bin\java.exe", "$jdk\bin\javac.exe",
    "$sdk\platforms\android-37.0\android.jar", "$sdk\build-tools\36.0.0\aapt2.exe",
    "$sdk\build-tools\36.0.0\d8.bat", "$sdk\platform-tools\adb.exe",
    "$project\gradlew.bat"
)) {
    if (!(Test-Path -LiteralPath $file -PathType Leaf)) { throw "Missing Android build prerequisite: $file" }
}

# Match complete JVM arguments, including quoted values and quoted whole options.
# A temp-looking string inside another property's value must stay intact.
function Remove-JavaTempOption([string]$options) {
    $argument = '(?<!\S)(?:[^\s"'']|"[^"]*"|''[^'']*'')+(?=\s|$)'
    return [regex]::Replace($options, $argument, {
        param($match)
        if ($match.Value -cmatch '^["'']?-Djava\.io\.tmpdir=') { return '' }
        return $match.Value
    }).Trim()
}

$previous = @{}
Push-Location $project
try {
    foreach ($name in 'JAVA_HOME','PATH','ANDROID_HOME','ANDROID_SDK_ROOT','GRADLE_USER_HOME','ANDROID_USER_HOME','JAVA_TOOL_OPTIONS','GRADLE_OPTS','TEMP','TMP') {
        $previous[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
    }
    $env:JAVA_HOME = $jdk
    $env:PATH = "$jdk\bin;$env:PATH"
    $env:ANDROID_HOME = $sdk
    $env:ANDROID_SDK_ROOT = $sdk
    $env:GRADLE_USER_HOME = "$project\.gradle\user-home"
    $env:ANDROID_USER_HOME = "$project\.gradle\android-home"
    if (!$env:TEMP -or $env:TEMP.TrimEnd('\') -eq "$env:LOCALAPPDATA\Temp") {
        $env:TEMP = "$project\.gradle\tmp"
        New-Item -ItemType Directory -Force -Path $env:TEMP | Out-Null
    }
    $env:TMP = $env:TEMP
    # Keep other JVM flags. Pass one temp override to the wrapper, and let child JVMs inherit TEMP/TMP.
    $env:JAVA_TOOL_OPTIONS = Remove-JavaTempOption $env:JAVA_TOOL_OPTIONS
    $env:GRADLE_OPTS = (Remove-JavaTempOption $env:GRADLE_OPTS) + ' "-Djava.io.tmpdir=' + $env:TEMP + '"'

    # Windows PowerShell represents redirected JVM stderr (including startup notices) as ErrorRecords.
    # Forward the text and use the actual native exit status for success/failure.
    $ErrorActionPreference = 'Continue'
    & .\gradlew.bat --no-daemon @tasks 2>&1 | ForEach-Object {
        if ($_ -is [System.Management.Automation.ErrorRecord]) { $_.Exception.Message }
        else { $_ }
    }
    $code = $LASTEXITCODE
    $ErrorActionPreference = 'Stop'
} finally {
    Pop-Location
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
    }
}
exit $code
