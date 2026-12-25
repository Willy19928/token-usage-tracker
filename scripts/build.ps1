param(
    [string]$Version  # internal/app/app.go names it unless given
)

$ErrorActionPreference = "Stop"
$ProjectRoot = Split-Path -Parent $PSScriptRoot
$Dist = Join-Path $ProjectRoot "dist"
$Go = if ($env:GO) { $env:GO } else { "go" }
$App = "tokenusage/internal/app"
$BuildDate = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$Commit = "source"
if (Test-Path -LiteralPath (Join-Path $ProjectRoot ".git")) {
    $GitCommit = git -C $ProjectRoot rev-parse --short HEAD 2>$null
    if ($LASTEXITCODE -eq 0 -and $GitCommit) {
        $Commit = ([string]$GitCommit).Trim()
        $TrackedChanges = git -C $ProjectRoot status --porcelain --untracked-files=no 2>$null
        if ($LASTEXITCODE -eq 0 -and $TrackedChanges) {
            $Commit = "$Commit-dirty"
        }
    }
}

New-Item -ItemType Directory -Force -Path $Dist | Out-Null

Push-Location $ProjectRoot
try {
    & $Go test ./...
    if ($LASTEXITCODE -ne 0) { throw "go test failed" }

    $Targets = @(
        @{ OS = "windows"; Arch = "amd64"; Suffix = ".exe" },
        @{ OS = "windows"; Arch = "arm64"; Suffix = ".exe" },
        @{ OS = "linux"; Arch = "amd64"; Suffix = "" },
        @{ OS = "linux"; Arch = "arm64"; Suffix = "" },
        @{ OS = "darwin"; Arch = "amd64"; Suffix = "" },
        @{ OS = "darwin"; Arch = "arm64"; Suffix = "" }
    )
    $Artifacts = @()
    foreach ($Target in $Targets) {
        $env:CGO_ENABLED = "0"
        $env:GOOS = $Target.OS
        $env:GOARCH = $Target.Arch
        $Name = "token-usage-$($Target.OS)-$($Target.Arch)$($Target.Suffix)"
        $Output = Join-Path $Dist $Name
        $Artifacts += $Output
        $Ldflags = "-s -w -X $App.Commit=$Commit -X $App.BuildDate=$BuildDate"
        if ($Version) { $Ldflags += " -X $App.Version=$Version" }
        & $Go build -trimpath -buildvcs=false -ldflags $Ldflags -o $Output ./cmd/token-usage
        if ($LASTEXITCODE -ne 0) { throw "build failed for $($Target.OS)/$($Target.Arch)" }
    }
} finally {
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Pop-Location
}

$ChecksumLines = $Artifacts |
    Sort-Object |
    ForEach-Object {
        $Hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $_).Hash.ToLowerInvariant()
        "$Hash  $(Split-Path -Leaf $_)"
    }
$Utf8NoBom = New-Object System.Text.UTF8Encoding($false)
# sha256sum -c takes a carriage return as part of the file name.
[System.IO.File]::WriteAllText((Join-Path $Dist "SHA256SUMS"), ($ChecksumLines -join "`n") + "`n", $Utf8NoBom)
Write-Host "Built artifacts in $Dist"
