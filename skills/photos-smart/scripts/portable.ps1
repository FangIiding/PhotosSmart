param([Parameter(Mandatory)][string]$Directory, [string]$Archive)
$ErrorActionPreference = "Stop"
$version = "v0.12.0"
$zipHash = "61B76A9D60BB2FA2BD263369C497830C96C23B10A5B4D49BB4954DC72D364048"
$exeHash = "5B52AE30A5022D192B35D43003F54B881D2302426A64DE9AD3F9A82CB03B29B8"
$target = Join-Path $Directory "PhotosSmart.exe"
if (Test-Path -LiteralPath $target) {
    if ((Get-FileHash -LiteralPath $target).Hash -ne $exeHash) { throw "Different executable already exists" }
    return "Verified $target"
}
Add-Type -AssemblyName System.IO.Compression.FileSystem
$temp = [IO.Path]::GetTempFileName()
try {
    if (!$Archive) {
        $Archive = $temp
        Invoke-WebRequest -UseBasicParsing -Uri "https://github.com/FangIiding/PhotosSmart/releases/download/$version/PhotosSmart-portable-Windows-x64.zip" -OutFile $Archive
    }
    $zip = [IO.Compression.ZipFile]::OpenRead((Resolve-Path -LiteralPath $Archive).Path)
    try {
        if ((Get-FileHash -LiteralPath $Archive).Hash -ne $zipHash) { throw "ZIP checksum mismatch" }
        if ($zip.Entries.Count -ne 1 -or $zip.Entries[0].FullName -cne "PhotosSmart.exe") { throw "Unexpected archive contents" }
        $stream = $zip.Entries[0].Open()
        try {
            if ((Get-FileHash -InputStream $stream -Algorithm SHA256).Hash -ne $exeHash) { throw "EXE checksum mismatch" }
        } finally { $stream.Dispose() }
        $folder = [IO.Directory]::CreateDirectory($ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Directory))
        [IO.Compression.ZipFileExtensions]::ExtractToFile($zip.Entries[0], (Join-Path $folder.FullName "PhotosSmart.exe"), $false)
    } finally { $zip.Dispose() }
} finally { Remove-Item -LiteralPath $temp }
"Verified $target"
