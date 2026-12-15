[CmdletBinding()]
param(
    [ValidateSet('auto','task','service')][string] $Mode = 'auto',
    [ValidatePattern('\A[0-9a-fA-F]{64}\z')][string] $Sha256,
    [ValidateSet('codex','claude','agy','cursor','all')][string] $Client,
    [switch] $Yes, [switch] $DryRun, [switch] $PurgeData, [switch] $NoHosts
)
$ErrorActionPreference = 'Stop'
function Assert-SeenzusGatewayPrivilegedFile([string] $Path) {
    $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
    if ($Mode -ne 'service' -and !$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { return }
    $trusted = @('S-1-5-18', 'S-1-5-32-544', 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464')
    $base = [Environment]::GetFolderPath('ProgramFiles') + '\'
    $item = Get-Item -LiteralPath $Path -Force
    if (!$item.FullName.StartsWith($base, [StringComparison]::OrdinalIgnoreCase)) {
        throw '管理员模式只允许运行位于 Program Files 下、权限受保护的本地发布包。请先将发布包复制到受保护目录，或使用普通用户终端。'
    }
    while ($item) {
        if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw '管理员安装路径不得包含重解析点。' }
        $acl = Get-Acl -LiteralPath $item.FullName
        $descriptor = [Security.AccessControl.RawSecurityDescriptor]::new($acl.GetSecurityDescriptorBinaryForm(), 0)
        if ($null -eq $descriptor.DiscretionaryAcl -or $trusted -notcontains $descriptor.Owner.Value) {
            throw "不可信的文件所有者或访问控制表 $($item.FullName)"
        }
        $mask = 0x500D0156
        if ($Mode -ne 'service' -and $item.FullName -eq [IO.Path]::GetPathRoot($item.FullName)) { $mask = 0x500D0040 }
        foreach ($ace in $descriptor.DiscretionaryAcl) {
            if (($ace.AceFlags -band [Security.AccessControl.AceFlags]::InheritOnly) -or $ace.AceType -eq 'AccessDenied') { continue }
            if ($ace.AceType -ne 'AccessAllowed' -or (($ace.AccessMask -band $mask) -and $trusted -notcontains $ace.SecurityIdentifier.Value)) {
                throw "拒绝从可被非管理员修改的位置运行程序 $($item.FullName)"
            }
        }
        if ($item -is [IO.FileInfo]) { $item = $item.Directory } else { $item = $item.Parent }
    }
}
$elevated = ([Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
Assert-SeenzusGatewayPrivilegedFile $PSCommandPath
if (!$DryRun -and !$Yes) { throw '请先用 -DryRun 预演，确认后传入 -Yes。' }
$localApp = [Environment]::GetFolderPath('LocalApplicationData')
$programs = [Environment]::GetFolderPath('ProgramFiles')
$service = Join-Path $programs 'seenzus-gateway\bin\seenzus-gateway.exe'
if ($Mode -eq 'service') {
    if ($Client) { throw '系统服务和个人 Agent 请分开卸载。' }
    $exe = $service
} else {
    $exe = Join-Path $localApp 'Programs\seenzus-gateway\bin\seenzus-gateway.exe'
    if ($Mode -eq 'auto' -and !(Test-Path -LiteralPath $exe) -and !(Test-Path -LiteralPath "$exe.install.json") -and
        ((Test-Path -LiteralPath $service) -or (Test-Path -LiteralPath "$service.install.json") -or
         ($PurgeData -and (Test-Path -LiteralPath (Join-Path $programs 'seenzus-gateway\data'))))) {
        throw '检测到系统服务。请以管理员权限指定 -Mode service。'
    }
}
$hasBinary = Test-Path -LiteralPath $exe
$hasReceipt = Test-Path -LiteralPath "$exe.install.json"
if (!$hasBinary -and !$hasReceipt -and !$PurgeData -and !$Client) {
    Write-Host '指定位置已无 seenzus-gateway 安装。'
    return
}
$Mode = if ($Mode -eq 'service') { 'service' } else { 'task' }
function Assert-SeenzusGatewayRegularFile([string] $Path) {
    $item = Get-Item -LiteralPath $Path -Force
    if ($item -isnot [IO.FileInfo] -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw '需要常规文件。' }
    for ($dir = $item.Directory; $dir; $dir = $dir.Parent) {
        if ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw '拒绝重定向的目录。' }
    }
}
$package = Split-Path -Parent $PSScriptRoot
$checks = Join-Path $package 'SHA256SUMS.txt'
$name = 'seenzus-gateway.exe'
if (!(Test-Path -LiteralPath $checks) -and !(Test-Path -LiteralPath (Join-Path $package $name))) {
    $checks = Join-Path $package 'output\m3\release\SHA256SUMS.txt'
    $name = 'seenzus-gateway-windows-amd64.exe'
}
if (!$Sha256) {
    if (!(Test-Path -LiteralPath $checks)) { throw '请使用安装时的发布包，或用 -Sha256 指定可信二进制摘要。' }
    Assert-SeenzusGatewayRegularFile $checks
    Assert-SeenzusGatewayPrivilegedFile $checks
    $lines = @(Get-Content -LiteralPath $checks | Where-Object { $_ -cmatch ('\A[0-9a-f]{64}  ' + [regex]::Escape($name) + '\z') })
    if ($lines.Count -ne 1) { throw '缺少唯一的二进制摘要。' }
    $Sha256 = $lines[0].Substring(0, 64)
}
if ($hasReceipt) {
    Assert-SeenzusGatewayRegularFile "$exe.install.json"
    Assert-SeenzusGatewayPrivilegedFile "$exe.install.json"
    $record = [IO.File]::ReadAllText("$exe.install.json") | ConvertFrom-Json
    if ($record.Binary -ine $exe -or $record.Mode -cne $Mode -or $record.SHA256 -ine $Sha256) { throw '安装收据不匹配。' }
} elseif ($hasBinary) { throw '缺少安装收据。' }
if ($hasBinary) {
    Assert-SeenzusGatewayRegularFile $exe
    Assert-SeenzusGatewayPrivilegedFile $exe
    if ((Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash -ine $Sha256) { throw '已安装程序的摘要不匹配。' }
}
# After interrupted removal the receipt or just the data stamp can remain.
# The verified release runs the native ownership and purge checks in both cases.
$entry = Join-Path (Split-Path -Parent $checks) $name
$copy = $null
if (!$elevated -and $hasBinary -and !(Test-Path -LiteralPath $entry)) {
    $copy = Join-Path ([IO.Path]::GetTempPath()) ('seenzus-gateway-uninstall-' + [guid]::NewGuid().ToString('N') + '.exe')
    [IO.File]::Copy($exe, $copy, $false)
    $entry = $copy
}
$locked = $null
try {
    if (!(Test-Path -LiteralPath $entry)) { throw '恢复卸载需要原发布包中的程序。' }
    Assert-SeenzusGatewayRegularFile $entry
    Assert-SeenzusGatewayPrivilegedFile $entry
    $locked = [IO.File]::Open($entry, 'Open', 'Read', 'Read')
    if ((Get-FileHash -Algorithm SHA256 -InputStream $locked).Hash -ine $Sha256) { throw '卸载程序的摘要不匹配。' }
    $exe = $entry
    $confirm = if ($DryRun) { '--dry-run' } else { '--yes' }
    if ($Client) {
        & $exe agent uninstall --client $Client.ToLowerInvariant() $confirm
        if ($LASTEXITCODE) { throw 'Agent 配置清理失败。' }
    }
    $options = @('uninstall','--mode',$Mode.ToLowerInvariant(),$confirm)
    if ($PurgeData) { $options += '--purge-data' }
    if ($NoHosts) { $options += '--no-hosts' }
    & $exe @options
    if ($LASTEXITCODE) { throw '卸载未完成，请查看上方的诊断。' }
    if (!$DryRun) {
        if ($PurgeData) { Write-Host 'seenzus-gateway 已卸载，网关数据已清理。' }
        else { Write-Host 'seenzus-gateway 已卸载，网关数据已保留。' }
    }
} finally {
    if ($locked) { $locked.Dispose() }
    if ($copy) { Remove-Item -LiteralPath $copy -Force }
}
