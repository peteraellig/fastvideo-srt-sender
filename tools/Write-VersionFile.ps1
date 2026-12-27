# Enters a new setup in srt-version.json of the website (read by update_windows.go). Called by installer\build-setup.ps1.
# Order when publishing: first the setup on GitHub (release v<version>, same file name), then this file on fastvideo.ch.
# Entries of the other programs and of macOS stay as they are. The same file in SRT Bridge, receiver and sender.
param([Parameter(Mandatory)][ValidateSet('bridge', 'receiver', 'sender')][string]$Program, [Parameter(Mandatory)][string]$Version,
    [Parameter(Mandatory)][string]$Setup, [string]$Site = $env:FASTVIDEO_SITE)
$ErrorActionPreference = 'Stop'
if (-not $Site) { return }
if (-not (Test-Path $Site)) { Write-Warning "$Site not found: srt-version.json not written"; return }
$repo = @{ bridge = 'srt-bridge'; receiver = 'fastvideo-srt-receiver'; sender = 'fastvideo-srt-sender' }[$Program]
$base = "https://github.com/peteraellig/$repo/releases"
$file = Join-Path $Site 'srt-version.json'
$lock = New-Object Threading.Mutex $false, 'fastvideo-srt-version-file' # two setups may be built at the same time
[void]$lock.WaitOne()
try {
    $all = [ordered]@{ bridge = [ordered]@{}; receiver = [ordered]@{}; sender = [ordered]@{} }
    if (Test-Path $file) {
        $old = [IO.File]::ReadAllText($file) | ConvertFrom-Json
        foreach ($p in $old.programs.PSObject.Properties) {
            $all[$p.Name] = [ordered]@{}
            foreach ($s in $p.Value.PSObject.Properties) { $all[$p.Name][$s.Name] = $s.Value }
        }
    }
    $all[$Program]['windows'] = [ordered]@{
        version = $Version
        url     = "$base/download/v$Version/$(Split-Path $Setup -Leaf)"
        sha256  = (Get-FileHash $Setup -Algorithm SHA256).Hash.ToLower()
        size    = (Get-Item $Setup).Length
        notes   = "$base/tag/v$Version"
    }
    $text = ([ordered]@{ format = 1; programs = $all } | ConvertTo-Json -Depth 6).Replace("`r`n", "`n") + "`n"
    [IO.File]::WriteAllText($file, $text, (New-Object Text.UTF8Encoding $false))
    Write-Host "srt-version.json: $Program $Version"
} finally { $lock.ReleaseMutex() }
