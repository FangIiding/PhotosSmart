$ErrorActionPreference = "Stop"
Push-Location $PSScriptRoot
try {
    Push-Location frontend
    try {
        pnpm.cmd install --frozen-lockfile --ignore-scripts
        if ($LASTEXITCODE) { throw "Dependency installation failed" }
        pnpm.cmd run build
        if ($LASTEXITCODE) { throw "Frontend build failed" }
    } finally { Pop-Location }
    go test -tags cli ./...
    if ($LASTEXITCODE) { throw "Go tests failed" }
    New-Item -ItemType Directory -Force bin | Out-Null
    $version = (Get-Content build/windows/info.json -Raw | ConvertFrom-Json).fixed.file_version
    go run ./internal/versionres
    if ($LASTEXITCODE) { throw "Version resource generation failed" }
    go build -buildvcs=false -trimpath -tags production -ldflags "-H windowsgui" -o bin/PhotosSmart.exe .
    if ($LASTEXITCODE) { throw "GUI build failed" }
    $meta = (Get-Item bin/PhotosSmart.exe).VersionInfo
    if ($meta.FileVersion -ne $version -or $meta.ProductVersion -ne $version) { throw "EXE version mismatch" }
    Copy-Item bin/PhotosSmart.exe "bin/PhotosSmart-v$version-win-x64.exe" -Force

} finally { Pop-Location }
