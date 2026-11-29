# Builds bin\fastvideo-streamer.exe (Go, no console window). Run media\Build-Media.ps1 first for streamer-media.exe.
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
    & $go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w -X main.version=$version" -o bin\fastvideo-streamer.exe .
    if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    Get-Item bin\fastvideo-streamer.exe | Select-Object Name, Length, LastWriteTime
} finally {
    Pop-Location
}
