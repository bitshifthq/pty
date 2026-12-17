param(
    [Parameter(Mandatory = $true)]
    [string] $Architecture,
    [Parameter(Mandatory = $true)]
    [int] $Build
)

$ErrorActionPreference = 'Stop'
$os = Get-CimInstance Win32_OperatingSystem
$nativeArchitecture = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
Write-Host "$($os.Caption) build $($os.BuildNumber) ($nativeArchitecture)"

if ($nativeArchitecture -ne $Architecture) {
    throw "Expected Windows on $Architecture."
}
if ($Build -eq 0) {
    if ($os.ProductType -ne 1 -or [int] $os.BuildNumber -lt 22000) {
        throw 'Expected Windows 11.'
    }
} elseif ($os.ProductType -eq 1 -or [int] $os.BuildNumber -ne $Build) {
    throw "Expected Windows Server build $Build."
}
