param([Parameter(Mandatory)][string]$Directory, [string]$Archive)
$ErrorActionPreference = "Stop"
$version = "v0.11.1-portable.1"
$zipHash = "CD6AC9ED5EEF6AAB786FBBCA3585657072CB3F2B079B7861E8E755D918398B4D"
$exeHash = "CB53A2A9D57BF74849E668608633B677B396D919E8F9EF0013885AC3676F0C20"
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
