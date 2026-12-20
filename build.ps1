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
    go build -buildvcs=false -trimpath -tags production -ldflags "-H windowsgui" -o bin/PhotosSmart.exe .
    if ($LASTEXITCODE) { throw "GUI build failed" }

} finally { Pop-Location }
