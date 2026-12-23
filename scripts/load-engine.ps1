[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Archive,
    [Parameter(Mandatory)][ValidatePattern('\A[0-9a-fA-F]{64}\z')][string] $Sha256
)
$ErrorActionPreference = 'Stop'
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if ($principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw '请使用普通用户终端。' }
$engine = 'seenzus-gateway-engine:2026.12.2'
$file = Get-Item -LiteralPath $Archive
if ($file -isnot [IO.FileInfo] -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
    $file.Name -cne "seenzus-gateway-engine-$($engine.Split(':')[1])-amd64.tar.gz") {
    throw '请选择 x64 引擎压缩包。'
}
$docker = (Get-Command docker.exe -CommandType Application | Select-Object -First 1).Source
$locked = [IO.File]::Open($file.FullName, 'Open', 'Read', 'Read')
try {
    if ((Get-FileHash -Algorithm SHA256 -InputStream $locked).Hash -ine $Sha256) { throw '引擎 SHA-256 不匹配。' }
    $existing = & $docker image ls -q $engine
    if ($LASTEXITCODE) { throw '请先启动 Docker。' }
    if ($existing) { throw '已有同名镜像。请换用干净的 Docker 环境。' }
    & $docker image load -i $file.FullName
    if ($LASTEXITCODE) { throw '导入镜像失败。' }
    $platform = & $docker image inspect --format '{{.Os}}/{{.Architecture}}' $engine
    if ($LASTEXITCODE -or $platform -cne 'linux/amd64') { throw '镜像平台不匹配。' }
    Write-Host "Verified $engine ($platform)"
} finally {
    $locked.Dispose()
}
