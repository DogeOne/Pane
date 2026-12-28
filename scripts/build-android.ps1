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

$previous = @{}
Push-Location $project
try {
    foreach ($name in 'JAVA_HOME','PATH','ANDROID_HOME','ANDROID_SDK_ROOT','GRADLE_USER_HOME','ANDROID_USER_HOME','JAVA_TOOL_OPTIONS','TEMP','TMP') {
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
    $env:JAVA_TOOL_OPTIONS = $env:JAVA_TOOL_OPTIONS + ' "-Djava.io.tmpdir=' + $env:TEMP + '"'
    & .\gradlew.bat --no-daemon @tasks
    $code = $LASTEXITCODE
} finally {
    Pop-Location
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
    }
}
exit $code
