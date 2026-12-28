# Run the real wrapper with stderr redirected as it is in callers that capture the build log.
$ErrorActionPreference = 'Stop'
$original = $env:JAVA_TOOL_OPTIONS
$originalGradle = $env:GRADLE_OPTS
try {
    $old = "$env:TEMP\old path"
    foreach ($options in @(
        ''
        "-Djava.io.tmpdir=$env:TEMP"
        ('"-Djava.io.tmpdir=' + $old + '" -Dpane.test=true')
        ('-Djava.io.tmpdir="' + $old + '" -Dpane.test=true')
        "-Djava.io.tmpdir='$old' -Dpane.test=true"
        "'-Djava.io.tmpdir=$old' -Dpane.test=true"
    )) {
        $env:JAVA_TOOL_OPTIONS = $options
        $log = & "$PSScriptRoot\build-android.ps1" --version 2>&1
        if ($LASTEXITCODE -ne 0 -or !($log -match '^Gradle 9\.6\.0$')) { throw 'Wrapper did not report Gradle 9.6.0' }
        if ($log -match 'NativeCommandError|Picked up JAVA_TOOL_OPTIONS:.*-Djava\.io\.tmpdir=') {
            throw 'Temp property duplicated or native stderr treated as a failure'
        }
        if ($options -match 'pane.test' -and !($log -match 'Picked up JAVA_TOOL_OPTIONS:.*-Dpane.test=true')) {
            throw 'Unrelated JVM option was lost'
        }
        if ([string]$env:JAVA_TOOL_OPTIONS -ne $options) { throw 'Caller JVM options changed' }
        if ($env:GRADLE_OPTS -ne $originalGradle) { throw 'Caller Gradle options changed' }
    }
    $log = & "$PSScriptRoot\build-android.ps1" --invalid-pane-test-option 2>&1
    if ($LASTEXITCODE -ne 1 -or !($log -match 'Unknown command-line option')) { throw 'Gradle error was lost' }
    Write-Output 'PASS Android wrapper JVM options, stderr and exit status'
} finally {
    $env:JAVA_TOOL_OPTIONS = $original
}
