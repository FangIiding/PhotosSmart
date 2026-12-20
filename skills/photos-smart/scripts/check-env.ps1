[CmdletBinding()]
param(
    [ValidateSet("Run","Build","Test","Audit","All")][string]$Mode="Run",
    [string]$GoBin="",
    [string]$NodeBin="",
    [string]$PnpmBin=""
)
$ErrorActionPreference="Stop"
function Show-ToolVersion([string]$Name,[string]$Folder,[string]$Flag,[string]$Pattern) {
    $cmd = if ($Folder) { Join-Path $Folder $Name } else { $Name }
    $app = Get-Command -Name $cmd -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (!$app) { Write-Output "$Name | not found in current search path"; return }
    try {
        $out = & $app.Source $Flag 2>&1
        $version = [string]($out | Select-Object -First 1)
        if ($LASTEXITCODE -ne 0) { throw "failed" }
        $status = if ($version -match $Pattern) { "matches reference" } else { "check compatibility" }
        Write-Output "$Name | $version | $status | $($app.Source)"
    } catch { Write-Output "$Name | version check failed | $($app.Source)" }
}
$oldPath=$env:Path
try {
    $bins=@($GoBin,$NodeBin,$PnpmBin) | Where-Object { $_ }
    if ($bins) { $env:Path=(@($bins)+$oldPath) -join ';' }
    if ($Mode -in "Run","All") {
        Write-Output "Windows 64-bit OS: $([Environment]::Is64BitOperatingSystem)"
        $locations=@('HKLM:\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\*','HKLM:\SOFTWARE\Microsoft\EdgeUpdate\Clients\*','HKCU:\SOFTWARE\Microsoft\EdgeUpdate\Clients\*')
        $wv=Get-ItemProperty -Path $locations -ErrorAction SilentlyContinue | Where-Object { $_.name -match 'WebView2' -and $_.pv -and $_.pv -ne '0.0.0.0' } | Select-Object -First 1
        if ($wv) { "WebView2 | $($wv.pv)" } else { "WebView2 | not detected in registry; verify by launching the GUI" }
    }
    if ($Mode -in "Test","Build","All") { Show-ToolVersion go.exe $GoBin version 'go1\.27\.4\b' }
    if ($Mode -in "Build","All") {
        Show-ToolVersion node.exe $NodeBin --version '^v24\.'
        Show-ToolVersion pnpm.cmd $PnpmBin --version '^11\.'
    }
    if ($Mode -in "Audit","All") {
        Show-ToolVersion python.exe "" --version '^Python 3\.'
        Show-ToolVersion git.exe "" --version '^git version'
    }
} finally { $env:Path=$oldPath }
