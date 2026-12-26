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

$originalAuth = Get-Content -Raw -LiteralPath $authPath
if ($originalAuth -notlike "*$placeholder*") {
    throw "auth.go does not contain the release secret placeholder. Refusing to build."
}

try {
    $patchedAuth = $originalAuth.Replace($placeholder, $secret)
    Set-Content -LiteralPath $authPath -Value $patchedAuth -NoNewline

    Push-Location $repoRoot
    try {
        $env:GOCACHE = Join-Path $repoRoot ".gocache"
        if (-not $SkipTests) {
            go test ./...
        }
        go build -trimpath -ldflags="-H windowsgui" -o $exePath .
        Get-FileHash -Algorithm SHA256 $exePath |
            ForEach-Object { "$($_.Hash.ToLower())  calendarr.exe" } |
            Set-Content -LiteralPath $checksumPath -NoNewline
        go run ./tools/release_signer -key $signingKeyPath -in $exePath -out $signaturePath

        if ($BuildLinux) {
            Remove-Item -LiteralPath $linuxPath, "$linuxPath.sha256", "$linuxPath.sig" -Force -ErrorAction SilentlyContinue
            $env:GOOS = "linux"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
            try {
                go build -trimpath -o $linuxPath .
                if ($LASTEXITCODE -ne 0) { throw "Linux build failed." }
            }
            finally {
                Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
            }
            $linuxHash = (Get-FileHash -Algorithm SHA256 $linuxPath).Hash.ToLower()
            Set-Content -LiteralPath "$linuxPath.sha256" -Value "$linuxHash  calendarr-linux-amd64" -NoNewline
            go run ./tools/release_signer -key $signingKeyPath -in $linuxPath -out "$linuxPath.sig"
            if ($LASTEXITCODE -ne 0) { throw "Signing the Linux build failed." }
        }

        if ($BuildInstaller) {
            $iscc = Get-Command "ISCC.exe" -ErrorAction SilentlyContinue
            $isccPath = if ($iscc) { $iscc.Source } else { "C:\Program Files (x86)\Inno Setup 6\ISCC.exe" }
            if (-not (Test-Path -LiteralPath $isccPath)) {
                throw "ISCC.exe was not found. Install Inno Setup 6 or add ISCC.exe to PATH."
            }
            & $isccPath $installerScriptPath
        }
    }
    finally {
        Pop-Location
    }
}
finally {
    Set-Content -LiteralPath $authPath -Value $originalAuth -NoNewline
}

$postBuildAuth = Get-Content -Raw -LiteralPath $authPath
if ($postBuildAuth -notlike "*$placeholder*") {
    throw "auth.go was not restored to the placeholder."
}

if ($BuildInstaller) {
    Write-Host "Built calendarr.exe, calendarr.exe.sha256, calendarr.exe.sig, and the installer."
} else {
    Write-Host "Built calendarr.exe, calendarr.exe.sha256, and calendarr.exe.sig."
}
if ($BuildLinux) {
    Write-Host "Built calendarr-linux-amd64, calendarr-linux-amd64.sha256, and calendarr-linux-amd64.sig."
}
