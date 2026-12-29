param([switch]$IncludeLegacyAgentTools)

# Only probe absolute local drive paths. Never echo malformed configuration,
# reinterpret a quoted path as a command or fall back to PATH for that root.
function Get-LocationLabel([string]$Path, [string]$Known) {
    if (!$Path) { return 'unset' }
    if ($Path -notmatch '\A[A-Za-z]:[\\/][^:*?"<>|\x00-\x1f]*\z') { return 'invalid' }
    try {
        $full = [IO.Path]::GetFullPath($Path)
        if ($full.TrimEnd('\') -eq $Known) { return 'known' }
    } catch { return 'invalid' }
    return 'other'
}

# The first capture is the complete version token returned in sanitized JSON.
$versionPatterns = @{
    git = '(?m)^git version ([0-9.]+(?:rc\d+\.)?(?:windows\.[0-9]+)?)\s'
    java = '(?m)^(?:java|openjdk) version "([0-9._+-]+)"'
    javac = '(?m)^javac ([0-9._+-]+)\s'
    adb = '(?m)^Version ([0-9.]+)(?:-|\s)'
    go = '(?m)^go version go([0-9.]+(?:rc[0-9]+)?)\s'
    ffmpeg = '(?m)^ffmpeg version ([A-Za-z0-9._+-]+)\s'
    ffprobe = '(?m)^ffprobe version ([A-Za-z0-9._+-]+)\s'
    'nvidia-smi' = '(?m)^([0-9.]+), ([A-Za-z0-9 _.-]+)\r?$'
}
if ($IncludeLegacyAgentTools) {
    $versionPatterns.codex = '(?m)^codex-cli ([0-9.]+)\s'
    $versionPatterns.agy = '(?m)^([0-9.]+)\s'
}
