# Builds the program and the setup dist\fastvideo-SRT-sender-Setup-<version>.exe (+ .sha256).
# The version comes from the VERSION file. Close the development copy first (its files in bin are rebuilt).
param([string]$VisualStudio = 'C:\Program Files\Microsoft Visual Studio\18\Community')
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$iscc = 'C:\Program Files\Inno Setup 7\ISCC.exe'
if (-not (Test-Path $iscc)) { $iscc = 'C:\Program Files (x86)\Inno Setup 6\ISCC.exe' }
if (-not (Test-Path $iscc)) { throw 'Inno Setup (ISCC.exe) not found' }
$running = Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith((Join-Path $root 'bin'), [StringComparison]::OrdinalIgnoreCase) }
if ($running) { throw 'Close fastvideo SRT sender (the copy in bin) first.' }

& (Join-Path $root 'tools\Check-Shared.ps1') | Out-Host

# Every setup gets its own version (Peter's rule): if a setup with this version was built already,
# the last number goes up by one first.
$versionFile = Join-Path $root 'VERSION'
$version = ([IO.File]::ReadAllText($versionFile)).Trim()
if (Test-Path (Join-Path $root "dist\fastvideo-SRT-sender-Setup-$version.exe")) {
    $parts = $version.Split('.')
    $parts[-1] = [string]([int]$parts[-1] + 1)
    $new = $parts -join '.'
    [IO.File]::WriteAllText($versionFile, "$new`n")
    Write-Host "version $version -> $new"
    $version = $new
}

& (Join-Path $root 'media\Build-Media.ps1') -VisualStudio $VisualStudio | Out-Host
& (Join-Path $root 'build.ps1') | Out-Host

# The payload is put together anew every time, from a fixed list: nothing else from bin gets in.
$payload = Join-Path $PSScriptRoot 'payload'
if (Test-Path $payload) { Remove-Item $payload -Recurse -Force }
$licenses = Join-Path $payload 'licenses'
New-Item -ItemType Directory -Force $licenses | Out-Null
foreach ($f in 'fastvideo-sender.exe', 'sender-media.exe', 'avcodec-62.dll', 'avformat-62.dll', 'avutil-60.dll',
        'swresample-6.dll', 'swscale-9.dll', 'libomt.dll', 'libvmx.dll', 'srt.dll', 'libopus-0.dll') {
    Copy-Item (Join-Path $root "bin\$f") $payload
}
# Visual C++ runtime next to the program (app-local), so the target PC needs no extra installer.
$crt = Get-ChildItem "$VisualStudio\VC\Redist\MSVC\*\x64\Microsoft.VC*.CRT" -Directory | Sort-Object FullName -Descending | Select-Object -First 1
if (-not $crt) { throw 'Visual C++ runtime files not found' }
foreach ($f in 'msvcp140.dll', 'vcruntime140.dll', 'vcruntime140_1.dll') { Copy-Item (Join-Path $crt.FullName $f) $payload }

# Piper (announcement of the test chart) with the English voice only, in its own folder "piper".
Copy-Item (Join-Path $root 'third_party\piper') (Join-Path $payload 'piper') -Recurse
Move-Item (Join-Path $payload 'piper\LICENSES.txt') (Join-Path $licenses 'piper-espeak-ng-onnxruntime.txt')
Copy-Item (Join-Path $root 'third_party\ffmpeg\LICENSE.txt') (Join-Path $licenses 'ffmpeg-LGPL.txt')
Copy-Item (Join-Path $root 'third_party\omt\LICENSE.txt') (Join-Path $licenses 'omt-vmx-LICENSE.txt')
# libsrt (MPL-2.0) with mbedTLS (Apache-2.0) linked in: srt.dll from third_party\build-srt.cmd
Copy-Item (Join-Path $root 'third_party\srt\LICENSE-srt-MPL-2.0.txt') (Join-Path $licenses 'libsrt-MPL-2.0.txt')
Copy-Item (Join-Path $root 'third_party\srt\LICENSE-mbedtls-Apache-2.0.txt') (Join-Path $licenses 'mbedtls-Apache-2.0.txt')
Copy-Item (Join-Path $root 'third_party\opus\LICENSE.txt') (Join-Path $licenses 'opus-BSD.txt')
# Firmware for the tally devices (usbtally\firmware, inside the program)
Copy-Item (Join-Path $root 'usbtally\firmware\LICENSES.txt') (Join-Path $licenses 'tally-firmware.txt')
$go = 'C:\Fastvideo_dev\work\go-runtime\go\bin\go.exe'
if (-not (Test-Path $go)) { $go = 'go' }
Push-Location $root
try {
    # gosrt (with openpgp and x/net) is no longer in the program since 0.2.1 (libsrt); only tools\ still use it.
    foreach ($module in 'github.com/jchv/go-webview2', 'github.com/jchv/go-winloader', 'golang.org/x/sys') {
        $dir = & $go list -m -f '{{.Dir}}' $module
        $text = if ($dir) { Get-ChildItem $dir -File -Filter 'LICENSE*' | Select-Object -First 1 }
        if ($text) { Copy-Item $text.FullName (Join-Path $licenses (($module -replace '[\\/]', '_') + '.txt')) }
        elseif ($module -eq 'github.com/benburkert/openpgp') {
            # A copy of golang.org/x/crypto/openpgp without its licence file: the files name the Go Authors and
            # their BSD licence, which golang.org/x/sys carries word for word.
            $bsd = Join-Path (& $go list -m -f '{{.Dir}}' golang.org/x/sys) 'LICENSE'
            [IO.File]::WriteAllText((Join-Path $licenses 'github.com_benburkert_openpgp.txt'),
                "github.com/benburkert/openpgp: source files (c) The Go Authors, BSD-style licence:`r`n`r`n" + [IO.File]::ReadAllText($bsd))
        }
        else { Write-Warning "no licence file found for $module" }
    }
} finally {
    Pop-Location
}

& $iscc /Qp "/DMyAppVersion=$version" (Join-Path $PSScriptRoot 'fastvideo_srt_sender.iss')
if ($LASTEXITCODE -ne 0) { throw 'ISCC failed' }

$name = "fastvideo-SRT-sender-Setup-$version.exe"
$setup = Join-Path $root "dist\$name"
$hash = (Get-FileHash $setup -Algorithm SHA256).Hash.ToLower()
[IO.File]::WriteAllText("$setup.sha256", "$hash  $name`n")   # no BOM
& (Join-Path $root 'tools\Write-VersionFile.ps1') -Program sender -Version $version -Setup $setup
Get-Item $setup | Select-Object Name, Length, LastWriteTime
