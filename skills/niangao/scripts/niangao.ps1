param(
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$ForwardArgs
)

$ErrorActionPreference = 'Stop'
$Repo = if ($env:NIANGAO_GITHUB_REPO) { $env:NIANGAO_GITHUB_REPO } else { 'guix4ever/niangao' }
$InstallDir = Join-Path $HOME '.niangao\bin'
$Bin = $env:NIANGAO_BIN

if (-not $Bin) {
    $Candidate = Join-Path $InstallDir 'niangao.exe'
    if (Test-Path $Candidate) {
        $Bin = $Candidate
    } else {
        $Cmd = Get-Command 'niangao.exe' -ErrorAction SilentlyContinue
        if ($Cmd) { $Bin = $Cmd.Source }
    }
}

if (-not $Bin -or -not (Test-Path $Bin)) {
    $Arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
    $Asset = "niangao-windows-$Arch.exe"
    $BaseUrl = "https://github.com/$Repo/releases/latest/download"
    try {
        $Latest = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest"
        if ($Latest.tag_name) { $BaseUrl = "https://github.com/$Repo/releases/download/$($Latest.tag_name)" }
    } catch {}
    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    $TmpExe = Join-Path $env:TEMP "niangao-dl-$PID.exe"
    $TmpSums = Join-Path $env:TEMP "niangao-sums-$PID.txt"

    Write-Error "[niangao] first-run bootstrap: downloading $Asset from github.com/$Repo ..."
    Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Asset" -OutFile $TmpExe
    try {
        Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS.txt" -OutFile $TmpSums
        $Line = Get-Content $TmpSums | Where-Object { $_ -match "\s+$Asset$" } | Select-Object -First 1
        if ($Line) {
            $Expected = ($Line -split '\s+')[0].ToLower()
            $Actual = (Get-FileHash -Algorithm SHA256 -Path $TmpExe).Hash.ToLower()
            if ($Expected -ne $Actual) {
                Remove-Item -Force $TmpExe -ErrorAction SilentlyContinue
                throw "[niangao] SHA256 mismatch for $Asset (expected $Expected, got $Actual)"
            }
        }
    } catch {
        if ($_.Exception.Message -like '*SHA256 mismatch*') { throw }
    } finally {
        Remove-Item -Force $TmpSums -ErrorAction SilentlyContinue
    }

    $Dest = Join-Path $InstallDir 'niangao.exe'
    Move-Item -Force $TmpExe $Dest
    $Bin = $Dest
}

& $Bin @ForwardArgs
exit $LASTEXITCODE
