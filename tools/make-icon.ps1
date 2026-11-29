# Builds the icon of fastvideo-streamer.exe from logo\fast_video_SRT.png:
#   logo\fast_video_SRT.ico            (16..256 pixels)
#   rsrc_windows_amd64.syso            (Go links a .syso in the package folder by itself)
# Run again only when the picture changes; the .syso stays in the folder. Needs the Windows SDK (rc) and MSVC (cvtres).
param([string]$VisualStudio = 'C:\Program Files\Microsoft Visual Studio\18\Community')
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Drawing
$root = Split-Path $PSScriptRoot -Parent
$source = [System.Drawing.Image]::FromFile((Join-Path $root 'logo\fast_video_SRT.png'))
$sizes = 16, 20, 24, 32, 40, 48, 64, 128, 256
$images = foreach ($size in $sizes) {
    $bitmap = New-Object System.Drawing.Bitmap $size, $size, ([System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $g = [System.Drawing.Graphics]::FromImage($bitmap)
    $g.InterpolationMode = 'HighQualityBicubic'; $g.PixelOffsetMode = 'HighQuality'; $g.SmoothingMode = 'HighQuality'
    $g.DrawImage($source, 0, 0, $size, $size)
    $g.Dispose()
    $memory = New-Object IO.MemoryStream
    $bitmap.Save($memory, [System.Drawing.Imaging.ImageFormat]::Png)
    $bitmap.Dispose()
    , $memory.ToArray()
}
$source.Dispose()
$ico = New-Object IO.MemoryStream
$w = New-Object IO.BinaryWriter $ico
$w.Write([uint16]0); $w.Write([uint16]1); $w.Write([uint16]$sizes.Count)
$offset = 6 + 16 * $sizes.Count
for ($i = 0; $i -lt $sizes.Count; $i++) {
    $edge = [byte]($sizes[$i] % 256)   # 0 means 256
    $w.Write($edge); $w.Write($edge); $w.Write([byte]0); $w.Write([byte]0)
    $w.Write([uint16]1); $w.Write([uint16]32); $w.Write([uint32]$images[$i].Length); $w.Write([uint32]$offset)
    $offset += $images[$i].Length
}
foreach ($image in $images) { $w.Write([byte[]]$image) }
$w.Flush()
[IO.File]::WriteAllBytes((Join-Path $root 'logo\fast_video_SRT.ico'), $ico.ToArray())

$work = Join-Path $env:LOCALAPPDATA 'FastVideoStreamerBuild'
New-Item -ItemType Directory -Force $work | Out-Null
Copy-Item (Join-Path $root 'logo\fast_video_SRT.ico') (Join-Path $work 'app.ico') -Force
[IO.File]::WriteAllText((Join-Path $work 'app.rc'), "1 ICON `"app.ico`"`r`n")
$cmd = Join-Path $work 'icon.cmd'
[IO.File]::WriteAllText($cmd, "@call `"$VisualStudio\VC\Auxiliary\Build\vcvars64.bat`" >nul 2>nul`r`ncd /d `"$work`"`r`nrc /nologo /fo app.res app.rc || exit /b 1`r`ncvtres /nologo /machine:x64 /out:rsrc_windows_amd64.syso app.res || exit /b 1`r`n")
& cmd.exe /c $cmd
if ($LASTEXITCODE -ne 0) { throw 'icon resource failed' }

# Go's linker refuses the two "absolute" symbols cvtres adds (@comp.id, @feat.00: "sectnum < 0").
# They are removed and the symbol numbers in the relocations are corrected.
$obj = [IO.File]::ReadAllBytes((Join-Path $work 'rsrc_windows_amd64.syso'))
$sections = [BitConverter]::ToUInt16($obj, 2)
$table = [BitConverter]::ToUInt32($obj, 8)
$count = [BitConverter]::ToUInt32($obj, 12)
$kept = New-Object IO.MemoryStream
$newNumber = @{}
$n = 0
for ($i = 0; $i -lt $count; ) {
    $at = $table + 18 * $i
    $records = 1 + $obj[$at + 17]
    if ([BitConverter]::ToInt16($obj, $at + 12) -ge 0) {
        $newNumber[[int]$i] = $n
        $kept.Write($obj, $at, 18 * $records)
        $n += $records
    }
    $i += $records
}
for ($s = 0; $s -lt $sections; $s++) {
    $head = 20 + 40 * $s
    $relocations = [BitConverter]::ToUInt32($obj, $head + 24)
    for ($r = 0; $r -lt [BitConverter]::ToUInt16($obj, $head + 32); $r++) {
        $at = $relocations + 10 * $r + 4
        $old = [int][BitConverter]::ToUInt32($obj, $at)
        if (-not $newNumber.ContainsKey($old)) { throw 'a relocation points to a removed symbol' }
        [BitConverter]::GetBytes([uint32]$newNumber[$old]).CopyTo($obj, $at)
    }
}
[BitConverter]::GetBytes([uint32]$n).CopyTo($obj, 12)
$out = New-Object IO.MemoryStream
$out.Write($obj, 0, $table)
$out.Write($kept.ToArray(), 0, $kept.Length)
$strings = $table + 18 * $count   # the string table follows the symbols
$out.Write($obj, $strings, $obj.Length - $strings)
[IO.File]::WriteAllBytes((Join-Path $root 'rsrc_windows_amd64.syso'), $out.ToArray())
Get-Item (Join-Path $root 'rsrc_windows_amd64.syso'), (Join-Path $root 'logo\fast_video_SRT.ico') | Select-Object Name, Length
