$ErrorActionPreference = 'Stop'
$guest = Get-Content "$PSScriptRoot\guest.json" -Raw | ConvertFrom-Json
Set-Location "$PSScriptRoot\source"
& ./.github/scripts/check-windows.ps1 -Architecture $guest.native_arch -Build $guest.build

$env:GOTOOLCHAIN = 'local'
$env:GOWORK = 'off'
$env:PATH = "$PSScriptRoot\go\bin;$env:PATH"

go version
$version = $guest.go_version
$actual = go env -json GOVERSION GOHOSTOS GOHOSTARCH GOOS GOARCH | ConvertFrom-Json
if ($LASTEXITCODE -ne 0 -or $actual.GOVERSION -ne "go$version" -or
    $actual.GOHOSTOS -ne $guest.os -or $actual.GOHOSTARCH -ne $guest.arch -or
    $actual.GOOS -ne $guest.os -or $actual.GOARCH -ne $guest.arch) {
    throw "Expected Go $version running natively on $($guest.os)/$($guest.arch). Found $actual."
}

go build ./...
if ($LASTEXITCODE -ne 0) { throw 'Go build failed.' }
$results = go test -count=1 -timeout=5m -json .
$status = $LASTEXITCODE
$results | Write-Output
if ($status -ne 0) { throw "Go test failed with exit code $status." }

$events = $results | ForEach-Object { ConvertFrom-Json -InputObject $_ }
if (($events | Where-Object Action -eq 'skip') -or
    !($events | Where-Object { $_.Action -eq 'pass' -and $_.Test })) {
    throw 'The suite must pass tests with zero skips.'
}
