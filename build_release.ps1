param(
    [string]$SecretFile = "release_secret.txt",
    [string]$SigningKeyFile = "release_signing_private_key.txt",
    [switch]$GenerateSigningKey,
    [switch]$SkipTests,
    [switch]$BuildInstaller,
    [switch]$BuildLinux
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $MyInvocation.MyCommand.Path
$authPath = Join-Path $repoRoot "auth.go"
$exePath = Join-Path $repoRoot "calendarr.exe"
$checksumPath = Join-Path $repoRoot "calendarr.exe.sha256"
$signaturePath = Join-Path $repoRoot "calendarr.exe.sig"
$secretPath = Join-Path $repoRoot $SecretFile
$signingKeyPath = Join-Path $repoRoot $SigningKeyFile
$linuxPath = Join-Path $repoRoot "calendarr-linux-amd64"
$installerScriptPath = Join-Path $repoRoot "calendarr.iss"
$placeholder = "REPLACE_WITH_RELEASE_GOOGLE_CLIENT_SECRET"

if ($GenerateSigningKey) {
    Push-Location $repoRoot
    try {
        go run ./tools/release_signer -generate -key $signingKeyPath
    }
    finally {
        Pop-Location
    }
    return
}

if (-not (Test-Path -LiteralPath $secretPath)) {
    throw "Missing $SecretFile. Create it locally with the Google OAuth client secret. This file is ignored and must not be committed."
}

$secret = (Get-Content -Raw -LiteralPath $secretPath).Trim()
if ([string]::IsNullOrWhiteSpace($secret)) {
    throw "$SecretFile is empty."
}

if (-not (Test-Path -LiteralPath $signingKeyPath)) {
    throw "Missing $SigningKeyFile. Run .\build_release.ps1 -GenerateSigningKey once, then back up the generated private key outside the repo."
}

# Runs a build step and stops the release if it fails. A failed step would
# otherwise leave an older file in place, which would then be signed.
function Invoke-Step([string]$What, [scriptblock]$Step) {
    & $Step
    if ($LASTEXITCODE -ne 0) { throw "$What failed (exit code $LASTEXITCODE). Nothing was released." }
}

$originalAuth = Get-Content -Raw -LiteralPath $authPath
if ($originalAuth -notlike "*$placeholder*") {
    throw "auth.go does not contain the release secret placeholder. Refusing to build."
}

# The secret goes into a temporary copy of auth.go, never into the repo.
$buildTemp = Join-Path ([IO.Path]::GetTempPath()) ("calendarr-build-" + [guid]::NewGuid().ToString("N"))
$overlay = Join-Path $buildTemp "overlay.json"
$utf8 = New-Object Text.UTF8Encoding($false)

try {
    New-Item -ItemType Directory -Path $buildTemp | Out-Null
    $patchedPath = Join-Path $buildTemp "auth.go"
    $source = [IO.File]::ReadAllText($authPath)
    [IO.File]::WriteAllText($patchedPath, $source.Replace($placeholder, $secret), $utf8)
    [IO.File]::WriteAllText($overlay, (@{ Replace = @{ $authPath = $patchedPath } } | ConvertTo-Json), $utf8)

    Push-Location $repoRoot
    try {
        $env:GOCACHE = Join-Path $repoRoot ".gocache"
        Remove-Item -LiteralPath $exePath, $checksumPath, $signaturePath -Force -ErrorAction SilentlyContinue
        if (Test-Path -LiteralPath $exePath) { throw "The old calendarr.exe is in use, so it can't be replaced." }
        if (-not $SkipTests) {
            Invoke-Step "Tests" { go test ./... }
        }
        Invoke-Step "Windows build" { go build -trimpath -overlay $overlay -ldflags="-H windowsgui" -o $exePath . }
        Get-FileHash -Algorithm SHA256 $exePath |
            ForEach-Object { "$($_.Hash.ToLower())  calendarr.exe" } |
            Set-Content -LiteralPath $checksumPath -NoNewline
        Invoke-Step "Signing" { go run ./tools/release_signer -key $signingKeyPath -in $exePath -out $signaturePath }

        if ($BuildLinux) {
            Remove-Item -LiteralPath $linuxPath, "$linuxPath.sha256", "$linuxPath.sig" -Force -ErrorAction SilentlyContinue
            $env:GOOS = "linux"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
            try {
                Invoke-Step "Linux build" { go build -trimpath -overlay $overlay -o $linuxPath . }
            }
            finally {
                Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
            }
            $linuxHash = (Get-FileHash -Algorithm SHA256 $linuxPath).Hash.ToLower()
            Set-Content -LiteralPath "$linuxPath.sha256" -Value "$linuxHash  calendarr-linux-amd64" -NoNewline
            Invoke-Step "Signing the Linux build" { go run ./tools/release_signer -key $signingKeyPath -in $linuxPath -out "$linuxPath.sig" }
        }

        if ($BuildInstaller) {
            $iscc = Get-Command "ISCC.exe" -ErrorAction SilentlyContinue
            $isccPath = if ($iscc) { $iscc.Source } else { "C:\Program Files (x86)\Inno Setup 6\ISCC.exe" }
            if (-not (Test-Path -LiteralPath $isccPath)) {
                throw "ISCC.exe was not found. Install Inno Setup 6 or add ISCC.exe to PATH."
            }
            Invoke-Step "Installer build" { & $isccPath $installerScriptPath }
        }
    }
    finally {
        Pop-Location
    }
}
finally {
    Remove-Item -LiteralPath $buildTemp -Recurse -Force -ErrorAction SilentlyContinue
}

if ($BuildInstaller) {
    Write-Host "Built calendarr.exe, calendarr.exe.sha256, calendarr.exe.sig, and the installer."
} else {
    Write-Host "Built calendarr.exe, calendarr.exe.sha256, and calendarr.exe.sig."
}
if ($BuildLinux) {
    Write-Host "Built calendarr-linux-amd64, calendarr-linux-amd64.sha256, and calendarr-linux-amd64.sig."
}
