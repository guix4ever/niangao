$ErrorActionPreference = 'Stop'
$Repo = if ($env:NIANGAO_GITHUB_REPO) { $env:NIANGAO_GITHUB_REPO } else { 'guix4ever/niangao' }
$InstallDir = Join-Path $HOME '.niangao\bin'
$Arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$Asset = "niangao-windows-$Arch.exe"
$BaseUrl = "https://github.com/$Repo/releases/latest/download"
try {
    $Latest = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest"
    if ($Latest.tag_name) { $BaseUrl = "https://github.com/$Repo/releases/download/$($Latest.tag_name)" }
} catch {}
$RawUrl = "https://raw.githubusercontent.com/$Repo/main"

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$DestExe = Join-Path $InstallDir 'niangao.exe'
$TmpExe = Join-Path $env:TEMP "niangao-install-$PID.exe"
$TmpSums = Join-Path $env:TEMP "niangao-sums-$PID.txt"

Write-Host "==> Downloading $Asset from github.com/$Repo ..."
Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Asset" -OutFile $TmpExe

try {
    Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS.txt" -OutFile $TmpSums
    $Line = Get-Content $TmpSums | Where-Object { $_ -match "\s+$Asset$" } | Select-Object -First 1
    if ($Line) {
        $Expected = ($Line -split '\s+')[0].ToLower()
        $Actual = (Get-FileHash -Algorithm SHA256 -Path $TmpExe).Hash.ToLower()
        if ($Expected -ne $Actual) {
            Remove-Item -Force $TmpExe -ErrorAction SilentlyContinue
            throw "SHA256 verification failed for $Asset"
        }
        Write-Host "==> SHA256 verified ($($Actual.Substring(0, 16))...)"
    }
} finally {
    Remove-Item -Force $TmpSums -ErrorAction SilentlyContinue
}

Move-Item -Force $TmpExe $DestExe

# Add ~/.niangao/bin to User PATH if not already present
$UserPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not ($UserPath -split ';' | Where-Object { $_ -eq $InstallDir })) {
    $NewPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
    [Environment]::SetEnvironmentVariable('Path', $NewPath, 'User')
    $env:Path = "$env:Path;$InstallDir"
}

function Install-SkillTo([string]$TargetDir) {
    $ScriptsDir = Join-Path $TargetDir 'scripts'
    New-Item -ItemType Directory -Force -Path $ScriptsDir | Out-Null
    Invoke-WebRequest -UseBasicParsing -Uri "$RawUrl/skills/niangao/SKILL.md" -OutFile (Join-Path $TargetDir 'SKILL.md')
    Invoke-WebRequest -UseBasicParsing -Uri "$RawUrl/skills/niangao/scripts/niangao.sh" -OutFile (Join-Path $ScriptsDir 'niangao.sh')
    Invoke-WebRequest -UseBasicParsing -Uri "$RawUrl/skills/niangao/scripts/niangao.ps1" -OutFile (Join-Path $ScriptsDir 'niangao.ps1')
}

$AgentSkillDir = Join-Path $HOME '.agents\skills\niangao'
Install-SkillTo $AgentSkillDir
Write-Host "==> Installed universal Skill to $AgentSkillDir"

# Auto-install into Doubao Desktop on Windows if present
$DoubaoCandidates = @(
    (Join-Path $env:LOCALAPPDATA 'Doubao\User Data'),
    (Join-Path $env:APPDATA 'Doubao')
)
foreach ($Root in $DoubaoCandidates) {
    if (Test-Path $Root) {
        Get-ChildItem -Path $Root -Directory -ErrorAction SilentlyContinue | ForEach-Object {
            $Ws = Join-Path $_.FullName '.doubao\agent_mode\workspace'
            if (Test-Path $Ws) {
                $DoubaoSkill = Join-Path $Ws '.user_skills\niangao'
                Install-SkillTo $DoubaoSkill
                Write-Host "==> Installed Skill into Doubao Desktop ($($_.Name))"
            }
        }
    }
}

Write-Host ""
Write-Host "Niangao (年糕) installed!"
Write-Host "  Binary : $DestExe"
Write-Host "  MCP    : { `"mcpServers`": { `"niangao`": { `"command`": `"$($DestExe -replace '\\','\\')`", `"args`": [`"mcp`"] } } }"
