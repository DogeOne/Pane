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
    Assert-Check ($Definition.type -ceq 'object' -and $Definition.required -is [array]) "$Context object requirements"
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
        'shared/protocol/README.md','scripts/check-env.ps1','scripts/probe-common.ps1','scripts/verify-t01.ps1','docs/p0/01-build-and-deps.md')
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
        Assert-Check ($doc.'$id' -ceq "https://pane.invalid/protocol/v1/$name") "Wrong schema ID in $name"
        Assert-Check ($doc.title -is [string] -and $doc.title -cmatch '^Pane v1 \S' -and $doc.type -ceq 'object') "Bad title or type in $name"
        $schemas[$name] = $doc
    }
    foreach ($name in $schemas.Keys) { Assert-References $schemas[$name] $name $schemas }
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

function Assert-Alternatives($Definition, [string[]]$Expected, [string]$Context) {
    Assert-Fields $Definition 'oneOf' $Context
    $choices = $Definition.oneOf
    Assert-Check ($choices -is [array] -and $choices.Count -eq $Expected.Count) "$Context oneOf count"
    $refs = foreach ($choice in $choices) { $choice.'$ref' }
    foreach ($name in $Expected) {
        Assert-Check ($refs -ccontains ('#/$defs/' + $name)) "$Context oneOf missing $name"
    }
}

function Assert-Digest($Field, [string]$Context) {
    Assert-Check ($Field.type -ceq 'string' -and $Field.pattern -ceq '^[0-9a-f]{64}$') "$Context SHA-256 constraint"
}

function Assert-ApprovalCondition($Definition, [string]$Ref) {
    Assert-Fields $Definition 'if','then','else' 'Approval condition'
    Assert-Check ($Definition.properties.approvalRef.'$ref' -ceq $Ref) 'Wrong approvalRef target'
    Assert-Check ($Definition.then.required -ccontains 'approvalRef' -and
        $Definition.else.not.required -ccontains 'approvalRef') 'Missing conditional approvalRef'
}

function Assert-Contracts($Schemas) {
    Assert-Alternatives $Schemas['envelope.schema.json'] message,frame 'Envelope'
    Assert-Alternatives $Schemas['auth-pairing-signaling.schema.json'] invite,challenge,response,confirmation,mtlsBinding,rotatingChannel,signedSignal,revoked 'Auth'
    Assert-Alternatives $Schemas['idempotency.schema.json'] record,lookup,rejection 'Ledger'
    Assert-Alternatives $Schemas['files.schema.json'] @(
        'permissions','browse','search','stat','entry','page','readRange','download','upload','uploadChunk',
        'uploadReady','uploadCommit','downloadChunk','finishDownload','downloadComplete','organize','recoverableDelete','rejection'
    ) 'Files'
    Assert-Alternatives $Schemas['media.schema.json'] @(
        'originalRange','tailRead','originalBytes','cancel','abort','start','getFmp4Segment','segment','playlist','getSegment','hlsSegment','position'
    ) 'Media'
    Assert-Alternatives $Schemas['agent-events.schema.json'] matrix,notification,catchUp,connection 'Agents'
    $envDefs = $Schemas['envelope.schema.json'].'$defs'
    Assert-Required $envDefs.message version,messageId,requestId,lane,payload 'Message'
    Assert-Fields $envDefs cancel,ping,pong,diagnostics 'Control'
    Assert-Check (($envDefs.lane.enum -join ',') -ceq 'control,playback,transfer') 'Incorrect priority lanes'
    Assert-Required $envDefs.frame maxChunkBytes,chunkIndex,chunkCount,chunkBase64Url 'Frame'
    Assert-Check ($envDefs.frame.properties.maxChunkBytes.maximum -eq 16384) 'RFC 8831 frame cap must be 16384'

    $auth = $Schemas['auth-pairing-signaling.schema.json'].'$defs'
    Assert-Required $auth.invite hostKeyFingerprint,inviteToken,singleUse,expiresAt 'Invite'
    Assert-Fields $auth challenge,response,confirmation,mtlsBinding,revoked,signedSignal 'Authentication'
    Assert-Required $auth.mtlsBinding deviceId,pairedIdentityFingerprint,peerCertificateKeyFingerprint,mutualVerification 'mTLS'
    Assert-Digest $auth.mtlsBinding.properties.pairedIdentityFingerprint 'Pinned identity'
    Assert-Digest $auth.mtlsBinding.properties.peerCertificateKeyFingerprint 'Peer key'
    Assert-Check ($auth.mtlsBinding.properties.mutualVerification.const -is [bool] -and
        $auth.mtlsBinding.properties.mutualVerification.const) 'mTLS must verify both peers'
    Assert-Required $auth.rotatingChannel keyScope,epochBucket,epochSeconds,acceptedOffsets,grantsAuthorization 'A1'
    $channel = $auth.rotatingChannel.properties
    Assert-Check ($channel.keyScope.const -ceq 'per_device_pairing_key' -and
        ($channel.acceptedOffsets.const -join ',') -ceq '-1,0,1' -and
        $false -eq $channel.grantsAuthorization.const) 'A1 channel grants rights or has wrong key scope or skew window'
    foreach ($kind in 'offer','answer','candidate') {
        Assert-Required $auth.$kind kind,senderDeviceId,recipientDeviceId,senderRole,recipientRole,sessionId,nonce,offerNonce,issuedAt,expiresAt,dtlsFingerprints $kind
        Assert-Check ($auth.$kind.properties.dtlsFingerprints.'$ref' -ceq '#/$defs/fingerprints') "$kind missing DTLS binding"
        if ($kind -in 'offer','answer') {
            Assert-Required $auth.$kind sdp $kind
            Assert-Check ($auth.$kind.properties.sdp.type -ceq 'string' -and $auth.$kind.properties.sdp.minLength -ge 1) "$kind empty SDP"
        }
    }
    Assert-Required $auth.answer offerDigest,answerNonce 'Answer binding'
    Assert-Required $auth.candidate offerDigest,answerDigest,answerNonce,candidate 'Candidate binding'
    Assert-Required $auth.signedSignal content,signature 'Signed signaling'
    Assert-Alternatives $auth.signedSignal.properties.content offer,answer,candidate 'Signed content'
    Assert-Required $auth.fingerprints.items algorithm,value 'DTLS fingerprint'
    Assert-Digest $auth.fingerprints.items.properties.value 'DTLS fingerprint'
    Assert-Check ($auth.fingerprints.minItems -ge 1) 'Empty DTLS fingerprint set allowed'

    $ledger = $Schemas['idempotency.schema.json'].'$defs'
    Assert-Required $ledger.binding deviceId,idempotencyKey,opType,payloadDigest,ttlSeconds 'Operation binding'
    Assert-Required $ledger.approvalTarget agentInstance,sessionId,turnId,approvalId,version,expiresAt 'Approval'
    Assert-Required $ledger.record binding,state 'Ledger record'
    Assert-Check ($ledger.record.properties.binding.'$ref' -ceq '#/$defs/binding' -and
        ($ledger.binding.if.properties.opType.enum -join ',') -ceq 'approve,deny') 'Missing approval operation binding'
    Assert-ApprovalCondition $ledger.binding '#/$defs/approvalTarget'
    Assert-Check (($ledger.record.properties.state.enum -join ',') -ceq 'pending,succeeded,failed,uncertain') 'Ledger states'
    Assert-Check ($ledger.rejection.properties.code.enum -ccontains 'idempotency_conflict') 'Missing conflict rejection'

    $files = $Schemas['files.schema.json'].'$defs'
    Assert-Fields $files browse,search,stat,upload,download,organize,readRange 'Files'
    Assert-Required $files.sharePath shareId,relativePath 'Share path'
    Assert-Alternatives $files.target sharePath,fileReference 'Query target'
    Assert-Alternatives $files.mutationTarget mutationSharePath,fileReference 'Mutation target'
    Assert-Required $files.fileReference fileId 'Opaque reference'
    $pathRules = $files.mutationSharePath.allOf
    Assert-Check ($pathRules.Count -eq 2 -and $pathRules[0].'$ref' -ceq '#/$defs/sharePath' -and
        $files.sharePath.properties.relativePath.type -ceq 'string' -and
        $pathRules[1].properties.relativePath.minLength -ge 1) 'Mutation path must be nonempty'
    foreach ($operation in 'upload','organize') {
        Assert-Required $files.$operation destination $operation
        Assert-Check ($files.$operation.properties.destination.'$ref' -ceq '#/$defs/mutationSharePath') "$operation destination permits root"
    }
    Assert-Check ($files.organize.properties.source.'$ref' -ceq '#/$defs/mutationTarget' -and
        $files.organize.if.properties.binding.properties.opType.const -ceq 'mkdir' -and
        $files.organize.then.not.required -ccontains 'source' -and
        $files.organize.else.required -ccontains 'source') 'Unsafe organize source'
    foreach ($operation in 'organize','recoverableDelete','uploadCommit') {
        Assert-Required $files.$operation binding $operation
        $binding = $files.$operation.properties.binding.allOf
        Assert-Check ($binding.Count -eq 2 -and $binding[0].'$ref' -ceq 'idempotency.schema.json#/$defs/binding') "$operation ledger binding"
        $op = $binding[1].properties.opType
        switch ($operation) {
            'organize' { Assert-Check (($op.enum -join ',') -ceq 'mkdir,rename,copy,move') 'Organize opType' }
            'recoverableDelete' { Assert-Check ($op.const -ceq 'recycle') 'Recycle opType' }
            'uploadCommit' { Assert-Check ($op.const -ceq 'upload_commit') 'Upload commit opType' }
        }
    }
    Assert-Required $files.fileVersion volumeSerial,fileId,size,mtimeUnixNano 'File version'
    foreach ($kind in 'download','downloadChunk','finishDownload','downloadComplete') {
        Assert-Required $files.$kind kind,fileId,fileVersion $kind
        Assert-Check ($files.$kind.properties.fileVersion.'$ref' -ceq '#/$defs/fileVersion') "$kind version binding"
    }
    Assert-Required $files.downloadChunk sha256 'Download chunk'
    Assert-Digest $files.downloadChunk.properties.sha256 'Download chunk'
    Assert-Required $files.downloadComplete wholeFileSha256 'Download completion'
    Assert-Digest $files.downloadComplete.properties.wholeFileSha256 'Whole file'
    Assert-Check ($files.permissions.properties.overlapPolicy.const -ceq 'strictest_wins') 'Share overlap policy'
    Assert-Required $files.recoverableDelete target,mode,failClosed 'Recycle'
    Assert-Check ($files.recoverableDelete.properties.target.'$ref' -ceq '#/$defs/mutationTarget' -and
        $files.recoverableDelete.properties.mode.const -ceq 'recycle_only' -and
        $files.recoverableDelete.properties.failClosed.const -is [bool] -and
        $files.recoverableDelete.properties.failClosed.const) 'Unsafe deletion mode'
    foreach ($code in 'reparse_point','ads','reserved_dos_device','multi_hardlink','external_reopen_unsafe') {
        Assert-Check ($files.rejection.properties.code.enum -ccontains $code) "A4 missing rejection $code"
    }

    $media = $Schemas['media.schema.json'].'$defs'
    Assert-Required $media.originalRange fileId,fileVersion,offset,length 'Original read'
    Assert-Fields $media tailRead,cancel,abort 'Read lifecycle'
    Assert-Check ($media.abort.properties.code.const -ceq 'version_mismatch') 'Missing version mismatch abort'
    Assert-Required $media.originalTimeline originalDurationMs,originalPositionMs,windowStartPtsMs,windowEndPtsMs,segmentStartPtsMs 'A3 timeline'
    Assert-Required $media.start targetPtsMs,quality,audioTrack,subtitleTrack,delivery 'A6 playback'
    Assert-Alternatives $media.start.properties.delivery fmp4,hls 'Delivery'
    Assert-Required $media.fmp4 format,sequential 'fMP4'
    Assert-Required $media.getFmp4Segment sessionId,sequence 'fMP4 pull'
    Assert-Required $media.segment sessionId,sequence,segmentType,isLast,timeline,dataBase64Url 'fMP4 segment'
    Assert-Check ($media.getFmp4Segment.properties.sequence.minimum -eq 1 -and
        $media.segment.if.properties.segmentType.const -ceq 'init' -and
        $media.segment.then.properties.sequence.const -eq 0 -and
        $media.segment.else.properties.sequence.minimum -eq 1) 'fMP4 sequence rule'
    Assert-Required $media.hls format,scope,prepopulate 'HLS'
    Assert-Required $media.playlist sessionId,timeline,segments 'HLS playlist'
    $segments = $media.playlist.properties.segments
    Assert-Required $segments.items segmentId,startPtsMs,durationMs,ready 'HLS segment'
    Assert-Check ($segments.type -ceq 'array' -and $segments.minItems -ge 1 -and
        $segments.items.properties.ready.const -is [bool] -and $media.hls.properties.prepopulate.const -is [bool]) 'Invalid HLS segment constraints'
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
    Assert-Required $events.notification eventType 'Notification type'
    Assert-Check ($events.notification.if.properties.eventType.const -ceq 'awaiting_approval') 'Missing approval event binding'
    Assert-ApprovalCondition $events.notification 'idempotency.schema.json#/$defs/approvalTarget'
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

function Assert-ContractRejected($Schemas, $Name, [scriptblock]$Edit, $Expected) {
    # Copy only the document being changed. A failure unrelated to the edit
    # must not make the regression test pass.
    $copy = $Schemas.Clone()
    $file = "$Name.schema.json"
    $copy[$file] = $Schemas[$file] | ConvertTo-Json -Depth 50 -Compress | ConvertFrom-Json
    & $Edit $copy[$file].'$defs' $copy[$file]
    try { Assert-Contracts $copy }
    catch {
        if ($_.Exception.Message -cne $Expected) { throw }
        return
    }
    throw "Verifier accepted an invalid $Name schema. Expected '$Expected'"
}

function Test-ContractRegressions($Schemas) {
    Assert-ContractRejected $Schemas envelope { param($d,$doc) $doc.oneOf = @() } 'Envelope oneOf count'
    $auth = 'auth-pairing-signaling'
    foreach ($field in 'pairedIdentityFingerprint','peerCertificateKeyFingerprint') {
        Assert-ContractRejected $Schemas $auth {
            param($d) $d.mtlsBinding.required = @($d.mtlsBinding.required -cne $field)
        } "mTLS must require $field"
    }
    foreach ($kind in 'offer','answer') {
        foreach ($field in 'sdp','dtlsFingerprints') {
            Assert-ContractRejected $Schemas $auth {
                param($d) $d.$kind.required = @($d.$kind.required -cne $field)
            } "$kind must require $field"
        }
    }
    Assert-ContractRejected $Schemas media {
        param($d) $segment = $d.playlist.properties.segments.items
        $segment.required = @($segment.required -cne 'ready')
    } 'HLS segment must require ready'
    Assert-ContractRejected $Schemas media {
        param($d) $d.hls.required = @($d.hls.required -cne 'prepopulate')
    } 'HLS must require prepopulate'
    Assert-ContractRejected $Schemas files {
        param($d) $d.recoverableDelete.required = @($d.recoverableDelete.required -cne 'failClosed')
    } 'Recycle must require failClosed'
    Assert-ContractRejected $Schemas files {
        param($d) $d.mutationSharePath.allOf[1].properties.relativePath.minLength = 0
    } 'Mutation path must be nonempty'
    Assert-ContractRejected $Schemas files {
        param($d) $d.organize.properties.source.'$ref' = '#/$defs/target'
    } 'Unsafe organize source'
    Assert-ContractRejected $Schemas files {
        param($d) $d.upload.properties.destination.'$ref' = '#/$defs/sharePath'
    } 'upload destination permits root'
    Assert-ContractRejected $Schemas files {
        param($d) $d.downloadComplete.required = @($d.downloadComplete.required -cne 'wholeFileSha256')
    } 'Download completion must require wholeFileSha256'
    Assert-ContractRejected $Schemas files {
        param($d) $d.downloadComplete.required = @($d.downloadComplete.required -cne 'fileVersion')
    } 'downloadComplete must require fileVersion'
    Assert-ContractRejected $Schemas idempotency {
        param($d) $d.binding.then.required = @()
    } 'Missing conditional approvalRef'
    Assert-ContractRejected $Schemas agent-events {
        param($d) $d.notification.then.required = @()
    } 'Missing conditional approvalRef'
}

# Independently launch a reported healthy executable. A matching filename or
# symlink alone does not establish that the OS can run it.
function Assert-Binary($Result, [string]$Name, [string]$Arguments, [string]$Directory) {
    Assert-Fields $Result status,version $Name
    Assert-Check ($Result.status -cin 'ok','broken','missing','timeout') "$Name invalid status"
    Assert-Check ($Result.status -ceq 'ok' -or $null -eq $Result.version) "$Name unexpected version on failure"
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
                $parsed = [regex]::Match($raw, $versionPatterns[$Name])
                $healthy = $parsed.Success
            }
        }
    } catch { $healthy = $false }
    finally { $p.Dispose() }
    Assert-Check ($healthy -eq ($Result.status -ceq 'ok')) "$Name execution disagrees with status $($Result.status)"
    if ($healthy) {
        Assert-Check ($Result.version -is [string] -and $Result.version -ceq $parsed.Groups[1].Value) "$Name version mismatch"
    }
}

function Assert-SdkInventory($Sdk, [string]$Path, [string]$Key) {
    Assert-Fields $Sdk 'exists','platforms','build-tools','cmdline-tools','ndk','platform-tools' $Key
    Assert-Check ($Sdk.exists -is [bool] -and $Sdk.exists -eq [IO.Directory]::Exists($Path)) "$Key presence mismatch"
    $count = 0
    foreach ($folder in 'platforms','build-tools','cmdline-tools','ndk') {
        $dir = [IO.Path]::Combine($Path, $folder)
        $installed = @(Get-ChildItem -LiteralPath $dir -Directory -ErrorAction SilentlyContinue |
            Select-Object -ExpandProperty Name | Where-Object { $_ -match '^(latest|(android-)?[0-9]+(\.[0-9]+)*(-rc[0-9]+)?)$' } |
            Sort-Object)
        Assert-Check ($Sdk.$folder -is [array] -and ($Sdk.$folder -join ',') -ceq ($installed -join ',')) "$Key $folder inventory mismatch"
        $count += $installed.Count
    }
    Assert-Binary $Sdk.'platform-tools' adb 'version' ([IO.Path]::Combine($Path, 'platform-tools'))
    # ANDROID_HOME may point to a platform-tools-only installation.
    Assert-Check (!$Sdk.exists -or $count -gt 0 -or $Sdk.'platform-tools'.status -cne 'missing') "$Key empty SDK inventory"
}

function Assert-Probe($Probe) {
    Assert-Fields $Probe os,powershell,git,jdk,androidSdk,go,ffmpeg,ffprobe,gpu,adb,codex,antigravity 'Probe'
    Assert-Fields $Probe.os windowsBuild,release 'OS'
    Assert-Fields $Probe.jdk JAVA_HOME,path,known 'JDK'
    Assert-Fields $Probe.androidSdk ANDROID_HOME,ANDROID_SDK_ROOT,known 'SDK'
    Assert-Fields $Probe.adb.devices listed,online,status 'ADB'
    Assert-Fields $Probe.gpu nvenc 'NVIDIA'
    $devices = $Probe.adb.devices
    if ($devices.status -ceq 'queried') {
        Assert-Check (($devices.online -is [int] -or $devices.online -is [long]) -and
            ($devices.listed -is [int] -or $devices.listed -is [long]) -and
            $devices.online -ge 0 -and $devices.online -le $devices.listed) 'Inconsistent ADB counts'
    } else {
        Assert-Check ($devices.status -ceq 'unverified' -and $null -eq $devices.online -and
            $null -eq $devices.listed) 'Unverified ADB query must have unknown counts'
    }
    Assert-Check ($Probe.gpu.nvenc -ceq 'unverified' -or
        ($Probe.gpu.nvenc -ceq 'encoder_listed_runtime_unverified' -and $Probe.ffmpeg.status -ceq 'ok')) 'Invalid NVENC status'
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
    $javaLocation = Get-LocationLabel $env:JAVA_HOME 'D:\Program Files\Java\jdk-17.0.4'
    Assert-Check ($Probe.jdk.JAVA_HOME.location -ceq $javaLocation) 'JAVA_HOME location mismatch'
    foreach ($tool in 'java','javac') {
        Assert-Binary $Probe.jdk.path.$tool $tool '-version'
        Assert-Binary $Probe.jdk.known.$tool $tool '-version' 'D:\Program Files\Java\jdk-17.0.4\bin'
        if ($javaLocation -in 'known','other') {
            Assert-Binary $Probe.jdk.JAVA_HOME.$tool $tool '-version' ([IO.Path]::Combine($env:JAVA_HOME, 'bin'))
        }
    }
    $roots = @{ known = 'D:\Android\Sdk'; ANDROID_HOME = $env:ANDROID_HOME; ANDROID_SDK_ROOT = $env:ANDROID_SDK_ROOT }
    foreach ($key in $roots.Keys) {
        $location = Get-LocationLabel $roots[$key] $roots.known
        Assert-Check ($Probe.androidSdk.$key.location -ceq $location) "$key location mismatch"
        if ($location -in 'known','other') {
            Assert-SdkInventory $Probe.androidSdk.$key $roots[$key] $key
        }
    }
}

try {
    Assert-Scaffold
    . (Join-Path $PSScriptRoot 'probe-common.ps1')
    Write-Output 'PASS scaffold'
    $schemas = Read-Schemas
    Assert-Contracts $schemas
    Write-Output "PASS $($schemas.Count) schemas, A1-A6 and RFC 8831"
    Test-ContractRegressions $schemas
    Write-Output 'PASS contract regression tests (invalid schema clones rejected)'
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
