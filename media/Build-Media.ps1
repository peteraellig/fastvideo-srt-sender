# Builds bin\streamer-media.exe with MSVC (Visual Studio 18) against the LGPL FFmpeg 8.1.3 in third_party\ffmpeg
# and the DeckLink type library of the installed Blackmagic Desktop Video driver.
param([string]$VisualStudio = 'C:\Program Files\Microsoft Visual Studio\18\Community')
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
$ffmpeg = Join-Path $root 'third_party\ffmpeg'
$omt = Join-Path $root 'third_party\omt'
$bin = Join-Path $root 'bin'
# Object files and import libraries go to the local disk: building on the NAS share is slow and cl.exe dislikes UNC temp files.
$work = Join-Path $env:LOCALAPPDATA 'FastVideoStreamerBuild'
New-Item -ItemType Directory -Force -Path $bin, $work | Out-Null

$dumpbin = Get-ChildItem "$VisualStudio\VC\Tools\MSVC\*\bin\Hostx64\x64\dumpbin.exe" | Sort-Object FullName -Descending | Select-Object -First 1
if (-not $dumpbin) { throw "MSVC not found under $VisualStudio" }
$decklink = @('C:\Program Files\Blackmagic Design\Desktop Video\DeckLinkAPI64.dll', 'C:\Program Files\Blackmagic Design\Blackmagic Desktop Video\DeckLinkAPI64.dll') | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
if (-not $decklink) { throw 'Blackmagic Desktop Video driver is required (DeckLinkAPI64.dll).' }
$compat = if ([Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($decklink)).Contains('IDeckLinkInput_v14_2_1')) { '#define SDI_DECKLINK_V14_2_1 1' } else { '' }
$header = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'decklink_import.h.in')).Replace('@DECKLINK_API_DLL@', $decklink.Replace('\', '/')).Replace('@DECKLINK_COMPAT@', $compat)
[IO.File]::WriteAllText((Join-Path $work 'decklink_import.h'), $header)

# Import libraries from the DLL exports (the FFmpeg package ships DLLs and headers only).
$imports = @()
foreach ($dllName in @('avcodec-62', 'avformat-62', 'avutil-60', 'swscale-9')) {
    $dll = Join-Path $ffmpeg "bin\$dllName.dll"
    $lib = Join-Path $work "$dllName.lib"
    if (-not (Test-Path $lib) -or (Get-Item $lib).LastWriteTime -lt (Get-Item $dll).LastWriteTime) {
        $exports = & $dumpbin.FullName /nologo /exports $dll
        $names = @($exports | ForEach-Object { if ($_ -match '^\s+\d+\s+[0-9A-F]+\s+[0-9A-F]+\s+(\w+)\s*$') { $Matches[1] } })
        if ($names.Count -lt 10) { throw "Cannot read exports from $dllName" }
        $def = Join-Path $work "$dllName.def"
        [IO.File]::WriteAllText($def, "LIBRARY $dllName.dll`nEXPORTS`n" + ($names -join "`n"))
        & (Join-Path $dumpbin.DirectoryName 'lib.exe') /nologo /machine:x64 "/def:$def" "/out:$lib" | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Import library failed: $dllName" }
    }
    $imports += '"' + $lib + '"'
}

$version = ([IO.File]::ReadAllText((Join-Path $root 'VERSION'))).Trim()
if ($version -notmatch '^[0-9.]+$') { throw "Unexpected VERSION: $version" }
$cmd = Join-Path $work 'build.cmd'
$text = '@call "' + $VisualStudio + '\VC\Auxiliary\Build\vcvars64.bat" >nul 2>nul' + "`r`n"
$text += 'cl /nologo /std:c++20 /EHsc /W3 /MD /O2 /utf-8 /DWIN32_LEAN_AND_MEAN /DSTREAMER_VERSION=\"' + $version + '\" /I"' + "$ffmpeg\include" + '" /I"' + $work + '" /I"' + $omt + '" /I"' + $PSScriptRoot + '" "' + "$PSScriptRoot\media.cpp" + '" /Fo"' + "$work\media.obj" + '" /Fe"' + "$bin\streamer-media.exe" + '" /link ' + ($imports -join ' ') + ' "' + "$omt\libomt.lib" + '" ole32.lib oleaut32.lib d3d11.lib d3dcompiler.lib dxgi.lib' + "`r`nexit /b %errorlevel%`r`n"
[IO.File]::WriteAllText($cmd, $text)
$ErrorActionPreference = 'Continue'   # cl writes notes to stderr; the exit code decides
& cmd.exe /c $cmd 2>&1 | ForEach-Object { "$_" }
$ErrorActionPreference = 'Stop'
if ($LASTEXITCODE -ne 0) { throw 'streamer-media build failed' }
foreach ($dll in Get-ChildItem (Join-Path $ffmpeg 'bin') -Filter *.dll) { Copy-Item $dll.FullName $bin -Force }
Copy-Item (Join-Path $omt 'libomt.dll') $bin -Force
Copy-Item (Join-Path $omt 'libvmx.dll') $bin -Force  # the video codec of OMT: without it only sound is sent
Write-Host "streamer-media $version built: $bin\streamer-media.exe"
