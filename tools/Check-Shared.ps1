# Checks before a setup is built (installer\build-setup.ps1):
#  - the files fastvideo SRT sender and receiver share must be the same in both projects;
#  - third_party (not in Git) must be complete and unchanged, as listed in third_party\MANIFEST.sha256.
# -UpdateManifest writes that list anew; only after a wanted change in third_party.
# This file is the same in both projects.
param([switch]$UpdateManifest)
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$projects = Split-Path $root -Parent
$name = Split-Path $root -Leaf
$other = if ($name -eq 'fastvideo_receiver') { 'fastvideo_sender_libsrt' } else { 'fastvideo_receiver' }

$shared = 'camnet\camnet_test.go', 'camnet\control.go', 'camnet\netaddr_test.go', 'camnet\netaddr_windows.go', 'camnet\streams.go', 'camnet\studio.go', 'camnet\visca.go', 'datalink\datalink.go', 'datalink\datalink_test.go', 'hang.go', 'hang_test.go', 'keyreq.go', 'keyreq_test.go', 'links.go', 'links_test.go', 'logfile.go', 'logfile_test.go',
    'awake_windows.go', 'netdrops.go', 'netdrops_test.go', 'netdrops_quiet_test.go', 'powerthrottle_windows.go', 'reopen_windows.go', 'reopen_windows_test.go', 'safefile.go', 'safefile_test.go', 'srtlib.go',
    'media\audio_join.h', 'media\cpu_convert.h', 'media\crash_report.h', 'media\gpu_path.h', 'media\interlace_sei.h',
    'media\low_latency_queue.h', 'media\ndi_input.h', 'media\ndi_runtime.h', 'media\omt_input.h', 'media\param_repeat.h',
    'media\receive_out.h', 'media\sdi_driver.h', 'media\sdi_input.h', 'media\sdi_out.h', 'media\source_clock.h', 'media\test_fault.h',
    'media\video_format.h', 'third_party\build-srt.cmd', 'tools\Check-Shared.ps1', 'tools\Write-VersionFile.ps1',
    'talkback\dsp.go', 'talkback\engine.go', 'talkback\opus_windows.go', 'talkback\talkback_test.go', 'talkback\wasapi_windows.go',
    'update_windows.go', 'update_windows_test.go', 'web\talk.css', 'web\talk.js', 'web\update.css', 'web\update.js'

function Read-Lines([string]$path) { [IO.File]::ReadAllText($path).Replace("`r`n", "`n") }

if (Test-Path (Join-Path $projects $other)) {
    $different = @($shared | Where-Object {
        $a = Join-Path $root $_; $b = Join-Path (Join-Path $projects $other) $_
        -not (Test-Path $a) -or -not (Test-Path $b) -or (Read-Lines $a) -cne (Read-Lines $b)
    })
    if ($different) { throw "Not the same in ${name} and ${other}: $($different -join ', ')" }
    Write-Host "$($shared.Count) shared files are the same as in $other"
} else { Write-Warning "$other not found next to this project: shared files not compared" }

# SRT Bridge has its own releases, so a difference there is only reported.
$bridge = Join-Path $projects 'srt_bridge\srtlib.go'
if ((Test-Path $bridge) -and (Read-Lines $bridge) -cne (Read-Lines (Join-Path $root 'srtlib.go'))) { Write-Warning 'srtlib.go differs from the one in srt_bridge' }

$third = Join-Path $root 'third_party'
$manifest = Join-Path $third 'MANIFEST.sha256'
$now = @{}
foreach ($f in Get-ChildItem $third -Recurse -File) {
    $rel = $f.FullName.Substring($third.Length + 1).Replace('\', '/')
    if ($rel -notin 'MANIFEST.sha256', 'build-srt.cmd', 'Thumbs.db') { $now[$rel] = (Get-FileHash -LiteralPath $f.FullName -Algorithm SHA256).Hash.ToLower() }
}
if ($UpdateManifest) {
    [IO.File]::WriteAllText($manifest, (($now.Keys | Sort-Object | ForEach-Object { "$($now[$_])  $_" }) -join "`n") + "`n")
    Write-Host "third_party\MANIFEST.sha256: $($now.Count) files"
    return
}
if (-not (Test-Path $manifest)) { throw 'third_party\MANIFEST.sha256 is missing' }
$want = @{}
foreach ($line in [IO.File]::ReadAllLines($manifest)) { if ($line -match '^([0-9a-f]{64})  (.+)$') { $want[$Matches[2]] = $Matches[1] } }
$wrong = @($want.Keys | Where-Object { $now[$_] -ne $want[$_] }) + @($now.Keys | Where-Object { -not $want.ContainsKey($_) })
if ($wrong) { throw "third_party is not as listed in MANIFEST.sha256 (missing, changed or new): $(($wrong | Sort-Object | Select-Object -First 10) -join ', ')" }
Write-Host "third_party: $($want.Count) files as listed"
