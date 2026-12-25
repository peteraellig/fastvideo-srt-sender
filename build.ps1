# Builds bin\fastvideo-sender.exe (Go, no console window). Run media\Build-Media.ps1 first for sender-media.exe.
$ErrorActionPreference = 'Stop'
$go = 'C:\Fastvideo_dev\work\go-runtime\go\bin\go.exe'
if (-not (Test-Path $go)) { $go = 'go' }
$env:GOTOOLCHAIN = 'local'
$env:CGO_ENABLED = '0'
Push-Location $PSScriptRoot
try {
    $version = ([IO.File]::ReadAllText((Join-Path $PSScriptRoot 'VERSION'))).Trim()
    & $go vet ./...
    if ($LASTEXITCODE -ne 0) { throw 'go vet failed' }
    # With bin\*-media.exe built, this also switches tiles in the real media process (TestLiveTiles).
    & $go test -count=1 . ./datalink ./talkback ./usbtally
    if ($LASTEXITCODE -ne 0) { throw 'go test failed' }
    & $go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w -X main.version=$version" -o bin\fastvideo-sender.exe .
    if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    # libsrt, loaded by the Go program (srtlib.go); built by third_party\build-srt.cmd
    $srt = Join-Path $PSScriptRoot 'third_party\srt\bin\srt.dll'
    if (-not (Test-Path $srt)) { throw 'third_party\srt\bin\srt.dll missing: run third_party\build-srt.cmd' }
    Copy-Item $srt bin -Force
    # Opus for the talkback (talkback\opus_windows.go)
    Copy-Item (Join-Path $PSScriptRoot 'third_party\opus\libopus-0.dll') bin -Force
    Get-Item bin\fastvideo-sender.exe | Select-Object Name, Length, LastWriteTime
} finally {
    Pop-Location
}
