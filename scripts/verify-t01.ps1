# Windows PowerShell 5.1. Missing development tools are valid audit findings.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2.0
$root = Split-Path -Parent $PSScriptRoot

function Assert-Check($Condition, [string]$Message) {
    if (!$Condition) { throw $Message }
}

function Assert-Fields($Object, [string[]]$Fields, [string]$Context) {
    foreach ($field in $Fields) {
        Assert-Check ($Object.PSObject.Properties.Name -ccontains $field) "$Context missing $field"
    }
}

function Assert-Required($Definition, [string[]]$Fields, [string]$Context) {
    Assert-Fields $Definition.properties $Fields $Context
    foreach ($field in $Fields) {
        Assert-Check ($Definition.required -ccontains $field) "$Context must require $field"
    }
}

function Assert-Scaffold {
    foreach ($dir in 'daemon','android','shared/protocol','scripts','docs/p0') {
        Assert-Check (Test-Path -LiteralPath (Join-Path $root $dir) -PathType Container) "Missing directory $dir"
    }
    $files = @('.gitignore','README.md','TASKS.md','daemon/README.md','android/README.md',
        'shared/protocol/README.md','scripts/check-env.ps1','scripts/verify-t01.ps1','docs/p0/01-build-and-deps.md')
    foreach ($name in 'envelope','auth-pairing-signaling','idempotency','files','media','agent-events') {
        $files += "shared/protocol/$name.schema.json"
    }
    foreach ($file in $files) {
        $path = Join-Path $root $file
        Assert-Check (Test-Path -LiteralPath $path -PathType Leaf) "Missing file $file"
        Assert-Check ((Get-Item -LiteralPath $path -Force).Length -gt 0) "Empty file $file"
    }
}

function Read-Schemas {
    $schemas = @{}
    foreach ($file in Get-ChildItem -LiteralPath (Join-Path $root 'shared/protocol') -Filter '*.schema.json' -File) {
        $name = $file.Name
        try { $doc = Get-Content -LiteralPath $file.FullName -Raw -Encoding UTF8 | ConvertFrom-Json }
        catch { throw "Invalid JSON in $name. $($_.Exception.Message)" }
        Assert-Fields $doc '$schema','$id','title','type' $name
        Assert-Check ($doc.'$schema' -ceq 'https://json-schema.org/draft/2020-12/schema') "Wrong dialect in $name"
        Assert-Check ($doc.'$id' -ceq "https://connect.invalid/protocol/v1/$name") "Wrong schema ID in $name"
        Assert-Check ($doc.title -is [string] -and $doc.title.Trim() -and $doc.type -ceq 'object') "Bad title or type in $name"
        $schemas[$name] = $doc
    }
    return $schemas
}

function Assert-References($Node, [string]$Source, $Schemas) {
    # v1 uses sibling roots and single-level $defs pointers only.
    if ($Node -is [array]) {
        foreach ($item in $Node) { Assert-References $item $Source $Schemas }
    } elseif ($Node -is [PSCustomObject]) {
        foreach ($prop in $Node.PSObject.Properties) {
            if ($prop.Name -cne '$ref') {
                Assert-References $prop.Value $Source $Schemas
                continue
            }
            $parts = $prop.Value -split '#/\$defs/', 2
            $target = $parts[0]
            if (!$target) { $target = $Source }
            Assert-Check ($Schemas.Keys -ccontains $target) "Unknown schema $target in $Source"
            if ($parts.Count -eq 2) {
                Assert-Fields $Schemas[$target].'$defs' $parts[1] "$Source reference to $target"
            }
        }
    }
}

function Assert-Contracts($Schemas) {
    foreach ($name in $Schemas.Keys) { Assert-References $Schemas[$name] $name $Schemas }
    $envDefs = $Schemas['envelope.schema.json'].'$defs'
    Assert-Required $envDefs.message version,messageId,requestId,lane,payload 'Message'
    Assert-Fields $envDefs cancel,ping,pong,diagnostics 'Control'
    Assert-Check (($envDefs.lane.enum -join ',') -ceq 'control,playback,transfer') 'Incorrect priority lanes'
    Assert-Required $envDefs.frame maxChunkBytes,chunkIndex,chunkCount,chunkBase64Url 'Frame'
    Assert-Check ($envDefs.frame.properties.maxChunkBytes.maximum -eq 16384) 'RFC 8831 frame cap must be 16384'

    $auth = $Schemas['auth-pairing-signaling.schema.json'].'$defs'
    Assert-Required $auth.invite hostKeyFingerprint,inviteToken,singleUse,expiresAt 'Invite'
    Assert-Fields $auth challenge,response,confirmation,mtlsBinding,revoked,signedSignal 'Authentication'
    Assert-Required $auth.rotatingChannel keyScope,epochBucket,epochSeconds,acceptedOffsets,grantsAuthorization 'A1'
    $channel = $auth.rotatingChannel.properties
    Assert-Check ($channel.keyScope.const -ceq 'per_device_pairing_key' -and
        ($channel.acceptedOffsets.const -join ',') -ceq '-1,0,1' -and
        $false -eq $channel.grantsAuthorization.const) 'A1 channel grants rights or has wrong key scope or skew window'
    foreach ($kind in 'offer','answer','candidate') {
        Assert-Required $auth.$kind senderDeviceId,recipientDeviceId,senderRole,recipientRole,sessionId,nonce,expiresAt,dtlsFingerprints $kind
    }
    Assert-Required $auth.signedSignal content,signature 'Signed signaling'
    Assert-Check ($auth.fingerprints.minItems -ge 1) 'Empty DTLS fingerprint set allowed'

    $ledger = $Schemas['idempotency.schema.json'].'$defs'
    Assert-Required $ledger.binding deviceId,idempotencyKey,opType,payloadDigest,ttlSeconds 'Operation binding'
    Assert-Required $ledger.approvalTarget agentInstance,sessionId,turnId,approvalId,version,expiresAt 'Approval'
    Assert-Check (($ledger.record.properties.state.enum -join ',') -ceq 'pending,succeeded,failed,uncertain') 'Ledger states'
    Assert-Check ($ledger.rejection.properties.code.enum -ccontains 'idempotency_conflict') 'Missing conflict rejection'

    $files = $Schemas['files.schema.json'].'$defs'
    Assert-Fields $files browse,search,stat,upload,download,organize,readRange 'Files'
    Assert-Required $files.sharePath shareId,relativePath 'Share path'
    Assert-Required $files.fileVersion volumeSerial,fileId,size,mtimeUnixNano 'File version'
    Assert-Check ($files.permissions.properties.overlapPolicy.const -ceq 'strictest_wins') 'Share overlap policy'
    Assert-Check ($files.recoverableDelete.properties.mode.const -ceq 'recycle_only' -and
        $true -eq $files.recoverableDelete.properties.failClosed.const) 'Unsafe deletion mode'
    foreach ($code in 'reparse_point','ads','reserved_dos_device','multi_hardlink','external_reopen_unsafe') {
        Assert-Check ($files.rejection.properties.code.enum -ccontains $code) "A4 missing rejection $code"
    }

    $media = $Schemas['media.schema.json'].'$defs'
    Assert-Required $media.originalRange fileId,fileVersion,offset,length 'Original read'
    Assert-Fields $media tailRead,cancel,abort 'Read lifecycle'
    Assert-Check ($media.abort.properties.code.const -ceq 'version_mismatch') 'Missing version mismatch abort'
    Assert-Required $media.originalTimeline originalDurationMs,originalPositionMs,windowStartPtsMs,windowEndPtsMs,segmentStartPtsMs 'A3 timeline'
    Assert-Required $media.start targetPtsMs,quality,audioTrack,subtitleTrack,delivery 'A6 playback'
    Assert-Check ($media.start.properties.mode.enum -ccontains 'audio_only' -and
        $media.fmp4.properties.format.const -ceq 'fmp4' -and $true -eq $media.fmp4.properties.sequential.const -and
        $media.hls.properties.scope.const -ceq 'session' -and $false -eq $media.hls.properties.prepopulate.const -and
        $true -eq $media.playlist.properties.segments.items.properties.ready.const) 'A6 stream policy'

    $events = $Schemas['agent-events.schema.json'].'$defs'
    Assert-Required $events.matrix codex,antigravity 'Agent matrix'
    Assert-Required $events.capabilities list_sessions,live_progress,continue_session,notifications,approval,create_task,interrupt,send_attachment 'Capabilities'
    Assert-Check (($events.capabilityStatus.enum -join ',') -ceq 'native_app,official_entry,remote_desktop,failed,unverified') 'Capability statuses'
    Assert-Required $events.notification seq,eventId,occurredAt,dedupeKey,delivery,thirdPartyPush,signalingRelay 'Notification'
    $eventProps = $events.notification.properties
    Assert-Fields $eventProps approvalRef 'Approval notification'
    Assert-Check ($eventProps.delivery.const -ceq 'direct_only' -and $false -eq $eventProps.thirdPartyPush.const -and
        $false -eq $eventProps.signalingRelay.const) 'Notifications must be direct only'
    Assert-Required $events.verifiedEvidence interfacesVerified,routesVerified,proxyRiskExcluded,redirectRiskExcluded 'A2 evidence'
    Assert-Check (($events.connection.properties.state.enum -join ',') -ceq 'lan,ipv6_direct,ipv4_direct,unverified_paused,offline') 'A2 states'
    Assert-Check ($events.connection.oneOf[1].required -ccontains 'selectedPair' -and
        $false -eq $events.connection.oneOf[2].properties.transmissionAllowed.const) 'A2 must pause unless verified'
    foreach ($state in 'requesting','granted','denied','revoked','system_picker','manual_guidance') {
        Assert-Check ($events.lanPermission.enum -ccontains $state) "A5 missing permission state $state"
    }
}

# Independently launch a reported healthy executable. A matching filename or
# symlink alone does not establish that the OS can run it.
function Assert-Binary($Result, [string]$Name, [string]$Arguments, [string]$Directory) {
    Assert-Fields $Result status,version $Name
    Assert-Check ($Result.status -cin 'ok','broken','missing','timeout') "$Name invalid status"
    if ($Directory) {
        $path = [IO.Path]::Combine($Directory, "$Name.exe")
        $found = [IO.File]::Exists($path)
    } else {
        $app = Get-Command "$Name.exe" -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        $found = $null -ne $app
        if ($found) { $path = $app.Source }
    }
    if (!$found) {
        Assert-Check ($Result.status -ceq 'missing') "$Name is missing but probe reported $($Result.status)"
        return
    }
    Assert-Check ($Result.status -cne 'missing') "$Name resolves but probe reported missing"
    $p = New-Object Diagnostics.Process
    $healthy = $false
    try {
        $p.StartInfo.FileName = $path
        $p.StartInfo.Arguments = $Arguments
        $p.StartInfo.UseShellExecute = $false
        $p.StartInfo.CreateNoWindow = $true
        $p.StartInfo.RedirectStandardOutput = $true
        $p.StartInfo.RedirectStandardError = $true
        $p.StartInfo.EnvironmentVariables['GOTOOLCHAIN'] = 'local'
        $p.StartInfo.EnvironmentVariables.Remove('FFREPORT')
        if ($p.Start()) {
            $out = $p.StandardOutput.ReadToEndAsync()
            $err = $p.StandardError.ReadToEndAsync()
            if (!$p.WaitForExit(8000)) { $p.Kill() }
            elseif ($p.ExitCode -eq 0 -and $out.Wait(1000) -and $err.Wait(1000)) {
                $raw = $out.Result + [Environment]::NewLine + $err.Result
                $healthy = $raw -match '\d+\.\d+'
                if ($Name -in 'ffmpeg','ffprobe') { $healthy = $raw -cmatch "(?m)^$Name version \S+" }
            }
        }
    } catch { $healthy = $false }
    finally { $p.Dispose() }
    Assert-Check ($healthy -eq ($Result.status -ceq 'ok')) "$Name execution disagrees with status $($Result.status)"
    if ($healthy) {
        Assert-Check ($Result.version -and $raw.Contains($Result.version)) "$Name version mismatch"
    }
}

function Assert-Probe($Probe) {
    Assert-Fields $Probe os,powershell,git,jdk,androidSdk,go,ffmpeg,ffprobe,gpu,adb,codex,antigravity 'Probe'
    Assert-Fields $Probe.os windowsBuild,release 'OS'
    Assert-Fields $Probe.jdk JAVA_HOME,path,known 'JDK'
    Assert-Fields $Probe.androidSdk ANDROID_HOME,ANDROID_SDK_ROOT,known 'SDK'
    Assert-Fields $Probe.adb.devices listed,online,status 'ADB'
    Assert-Fields $Probe.gpu nvenc 'NVIDIA'
    Assert-Binary $Probe.git git '--version'
    Assert-Binary $Probe.go go 'version'
    foreach ($tool in 'ffmpeg','ffprobe') {
        Assert-Fields $Probe.$tool winGetLink,bundledCandidates $tool
        Assert-Binary $Probe.$tool $tool '-version'
    }
    Assert-Binary $Probe.gpu nvidia-smi '--query-gpu=driver_version,name --format=csv,noheader'
    Assert-Binary $Probe.adb.path adb 'version'
    Assert-Binary $Probe.codex codex '--version'
    Assert-Binary $Probe.antigravity agy '--version'
    foreach ($tool in 'java','javac') {
        Assert-Binary $Probe.jdk.path.$tool $tool '-version'
        Assert-Binary $Probe.jdk.known.$tool $tool '-version' 'D:\Program Files\Java\jdk-17.0.4\bin'
        if ($env:JAVA_HOME) {
            Assert-Binary $Probe.jdk.JAVA_HOME.$tool $tool '-version' ([IO.Path]::Combine($env:JAVA_HOME, 'bin'))
        }
    }
    $roots = @{ known = 'D:\Android\Sdk'; ANDROID_HOME = $env:ANDROID_HOME; ANDROID_SDK_ROOT = $env:ANDROID_SDK_ROOT }
    foreach ($key in $roots.Keys) {
        if ($roots[$key]) {
            $sdk = $Probe.androidSdk.$key
            Assert-Fields $sdk 'platforms','build-tools','cmdline-tools','ndk','platform-tools' $key
            Assert-Binary $sdk.'platform-tools' adb 'version' ([IO.Path]::Combine($roots[$key], 'platform-tools'))
        }
    }
}

try {
    Assert-Scaffold
    Write-Output 'PASS scaffold'
    $schemas = Read-Schemas
    Assert-Contracts $schemas
    Write-Output "PASS $($schemas.Count) schemas, A1-A6 and RFC 8831"
    $rawProbe = & (Join-Path $PSScriptRoot 'check-env.ps1') -Json
    Assert-Check ($rawProbe -is [string]) 'Expected a single JSON document on stdout'
    $probe = $rawProbe | ConvertFrom-Json
    Assert-Probe $probe
    Write-Output "PASS probe and binary health (Go $($probe.go.status), FFmpeg $($probe.ffmpeg.status), FFprobe $($probe.ffprobe.status))"
    $audit = Get-Content -LiteralPath (Join-Path $root 'docs/p0/01-build-and-deps.md') -Raw -Encoding UTF8
    foreach ($heading in 'Environment Probe','Dependency Matrix','Gaps/Blockers','Reproducible Build Plan') {
        Assert-Check ($audit -cmatch "(?m)^## $heading\s*$") "Missing audit section $heading"
    }
    foreach ($term in 'JAVA_HOME','ANDROID_HOME','WinGet','Go','FFmpeg','FFprobe','ADB','NVENC','modernc.org/sqlite','Pion','Media3') {
        Assert-Check ($audit.Contains($term)) "Missing audit finding for $term"
    }
    # The audit is a historical snapshot. Later tool upgrades should be visible.
    foreach ($version in $probe.os.windowsBuild,$probe.powershell,$probe.git.version,$probe.jdk.known.java.version,
        $probe.gpu.version,$probe.codex.version,$probe.antigravity.version) {
        if ($version -and !$audit.Contains($version)) { Write-Output "INFO version $version differs from P0-01 snapshot" }
    }
    Write-Output 'PASS P0-01 audit'
    exit 0
} catch {
    [Console]::Error.WriteLine("FAIL T01 at line $($_.InvocationInfo.ScriptLineNumber): $($_.Exception.Message)")
    exit 1
}
