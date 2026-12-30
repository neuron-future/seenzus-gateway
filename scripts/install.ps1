[CmdletBinding(DefaultParameterSetName='Local')]
param(
    [Parameter(ParameterSetName='Local')][string] $BinaryPath,
    [Parameter(ParameterSetName='Remote', Mandatory)][string] $ReleaseUrl,
    [string] $EngineImage,
    [ValidatePattern('\Asha256:[a-f0-9]{64}\z')][string] $RetainLocalId,
    [ValidatePattern('\A[0-9a-fA-F]{64}\z')][string] $Sha256,
    [ValidateSet('auto','task','service')][string] $Mode = 'auto',
    [ValidateSet('codex','claude','agy','cursor','all')][string] $Client,
    [switch] $ReadOnly, [switch] $NoHosts, [switch] $DryRun,
    [string] $CurrentPackage
)
$ErrorActionPreference = 'Stop'
function Assert-SeenzusGatewayPrivilegedFile([string] $Path) {
    $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
    if (!$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { return }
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
        if ($item.FullName -eq [IO.Path]::GetPathRoot($item.FullName)) { $mask = 0x500D0040 }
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
if ($elevated) {
    Assert-SeenzusGatewayPrivilegedFile $PSCommandPath
    if ($ReleaseUrl) { throw '请先用普通用户身份下载并验证发布包，再将其复制到受保护目录。' }
}
if ($DryRun -and $Client) {
    Write-Host '可选本机配置并接入设备（含设备控制），或仅查看（-ReadOnly）。'
    if ($ReadOnly) { Write-Host '本次选择仅查看。' }
    else { Write-Host '本次选择本机配置并接入设备（含设备控制）。' }
}
if ($ReadOnly -and !$Client) { throw '-ReadOnly 需要同时指定 -Client。' }
if ($Client -and $Mode -eq 'service') { throw '系统服务和个人 Agent 请分开安装。' }
$download = $null
$locked = $null
$package = Split-Path -Parent $PSScriptRoot
if ((Test-Path -LiteralPath (Join-Path $package 'engine-image.txt')) -or
    (Test-Path -LiteralPath (Join-Path $package 'engine-debian-packages.tsv'))) {
    if ($ReleaseUrl -or $BinaryPath) { throw 'Use only the binary in the verified package.' }
}
$oldCurrentPackage = $env:SEENZUS_GATEWAY_CURRENT_PACKAGE
$oldRetainId = $env:SEENZUS_GATEWAY_RETAIN_LOCAL_ID
$oldInstallEngine = $env:SEENZUS_GATEWAY_INSTALL_ENGINE
try {
    if ($PSCmdlet.ParameterSetName -eq 'Remote') {
        if (!$Sha256 -or $ReleaseUrl -cnotmatch '\Ahttps://github\.com/[\w-]+/[\w.-]+/releases/download/[\w.-]+/seenzus-gateway-windows-amd64\.exe\z') {
            throw '请提供 GitHub Release 的 Windows 可执行文件 HTTPS 地址和可信的 -Sha256。'
        }
        if ($DryRun) {
            Write-Host '预演。安装时将下载 Windows 发布文件，核对 SHA-256，再执行安装。'
            Write-Host "启动方式 $Mode，跳过 hosts $NoHosts，Agent $Client。"
            return
        }
        $download = Join-Path ([IO.Path]::GetTempPath()) ('seenzus-gateway-' + [guid]::NewGuid().ToString('N') + '.exe')
        Invoke-WebRequest -Uri $ReleaseUrl -UseBasicParsing -OutFile $download -TimeoutSec 180
        $BinaryPath = $download
    } elseif (!$BinaryPath) {
        $BinaryPath = Join-Path $package 'seenzus-gateway.exe'
        Assert-SeenzusGatewayPrivilegedFile (Join-Path $package 'SHA256SUMS.txt')
        $checks = @(Get-Content -LiteralPath (Join-Path $package 'SHA256SUMS.txt'))
        if ($checks.Count -ne 1 -or $checks[0] -cnotmatch '\A([0-9a-f]{64})  seenzus-gateway\.exe\z') {
            throw '找不到有效的发布包校验值。使用本地构建产物请显式指定 -BinaryPath。'
        }
        if ($Sha256 -and $Sha256 -ine $Matches[1]) { throw 'Conflicting binary checksum.' }
        $Sha256 = $Matches[1]
    }
    $file = Get-Item -LiteralPath $BinaryPath
    if ($file -isnot [IO.FileInfo] -or $file.Extension -ine '.exe' -or
        $file.FullName -notmatch '\A[A-Za-z]:\\' -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw '需要本地 Windows 可执行文件。'
    }
    $exe = $file.FullName
    Assert-SeenzusGatewayPrivilegedFile $exe
    $locked = [IO.File]::Open($exe, 'Open', 'Read', 'Read')
    if ($Sha256 -and (Get-FileHash -Algorithm SHA256 -InputStream $locked).Hash -ine $Sha256) {
        throw 'SHA-256 不匹配，安装已终止。'
    }
    $refFile = Join-Path $package 'engine-image.txt'
    $pinnedPackage = Test-Path -LiteralPath $refFile
    if ($pinnedPackage) {
        Assert-SeenzusGatewayPrivilegedFile $refFile
        $item = Get-Item -LiteralPath $refFile -Force
        if ($item -isnot [IO.FileInfo] -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Invalid engine reference file.' }
        $pin = [Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($refFile))
        if ($pin -cnotmatch '\Aghcr\.io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}\n\z') { throw 'Invalid engine pin.' }
        $pin = $pin.TrimEnd([char]10)
        if ($EngineImage -and $EngineImage -cne $pin) { throw 'Explicit engine conflicts with package.' }
        $EngineImage = $pin
    } elseif (Test-Path -LiteralPath (Join-Path $package 'engine-debian-packages.tsv')) { throw 'Missing engine pin. Restore the verified ZIP.' }
    $env:SEENZUS_GATEWAY_INSTALL_ENGINE = if ($pinnedPackage) { $EngineImage } else { $null }
    if ($RetainLocalId -and (!$pinnedPackage -or $Mode -ne 'task')) { throw 'Retaining the original local engine requires a signed personal task package.' }
    if ($CurrentPackage -and !$RetainLocalId) { throw 'Current package requires the original retained ID.' }
    $env:SEENZUS_GATEWAY_CURRENT_PACKAGE = $CurrentPackage
    $env:SEENZUS_GATEWAY_RETAIN_LOCAL_ID = $RetainLocalId
    $options = @('install','--mode',$Mode.ToLowerInvariant(),'--yes','--json')
    if ($NoHosts) { $options += '--no-hosts' }
    if ($DryRun) {
        & $exe @options --dry-run
        if ($LASTEXITCODE) { throw '安装预演失败。' }
        if ($Client) {
            $registration = @('agent','install','--client',$Client.ToLowerInvariant(),'--dry-run','--json')
            if ($ReadOnly) { $registration += '--read-only' }
            & $exe @registration
            if ($LASTEXITCODE) { throw 'Agent 预演失败。' }
        }
        return
    }
    if ($Mode -eq 'auto' -or !$pinnedPackage) {
        $preview = & $exe @options --dry-run
        if ($LASTEXITCODE) { Write-Output $preview; throw '无法确定启动方式。' }
        $Mode = ($preview | ConvertFrom-Json).data.mode
        if ($Mode -eq 'service' -and $Client) {
            throw '检测到系统服务环境。请分开安装系统服务与个人 Agent。'
        }
        $options[2] = $Mode
    }
    if ($Mode -eq 'service') {
        if (!$elevated) { throw '系统服务需要使用管理员终端和权限受保护的本地发布包。' }
        if ($EngineImage -and $EngineImage -cnotmatch '\Aghcr\.io/[a-z0-9_-]+/seenzus-gateway-engine@sha256:[a-f0-9]{64}\z') {
            throw '需要包含可信 SHA-256 摘要的 GHCR 引擎引用。'
        }
        # Docker, Compose and image preparation run under the service account.
    } else {
        if ($elevated) { throw '个人任务安装请使用普通用户终端。' }
        if (!$pinnedPackage) {
            $locations = @(
                (Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'Docker\Docker\resources\bin\docker.exe')
            )
            $locations += Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'Programs\DockerDesktop\resources\bin\docker.exe'
            $docker = $locations | Where-Object { Test-Path -LiteralPath $_ -PathType Leaf } | Select-Object -First 1
            if (!$docker) {
                $docker = (Get-Command docker.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
            }
            if (!$docker) { throw '请安装 Docker Desktop。' }
            & $docker info --format '{{.ServerVersion}}' | Out-Null
            if ($LASTEXITCODE) { throw '请先启动 Docker。' }
            & $docker compose version | Out-Null
            if ($LASTEXITCODE) { throw '请安装 Docker Compose。' }
            $engine = 'seenzus-gateway-engine:2026.12.2'
            $localImage = & $docker image ls --quiet $engine
            if ($LASTEXITCODE) { throw '无法查询本地镜像。' }
            if (!$localImage) {
                if ($EngineImage) {
                    if ($EngineImage -cnotmatch '\Aghcr\.io/[a-z0-9_-]+/seenzus-gateway-engine@sha256:[a-f0-9]{64}\z') {
                        throw '需要包含可信 SHA-256 摘要的 GHCR 引擎引用。'
                    }
                    & $docker pull $EngineImage
                    if ($LASTEXITCODE) { throw '引擎镜像拉取失败。' }
                    $refs = & $docker image inspect --format '{{json .RepoDigests}}' $EngineImage
                    if ($LASTEXITCODE -or ($refs | ConvertFrom-Json) -cnotcontains $EngineImage) { throw '引擎镜像摘要不匹配。' }
                    & $docker image tag $EngineImage $engine
                    if ($LASTEXITCODE) { throw '无法标记引擎镜像。' }
                } elseif (!$ReleaseUrl -and (Test-Path -LiteralPath (Join-Path $package 'engine\Dockerfile') -PathType Leaf)) {
                    & $docker build -t $engine -f (Join-Path $package 'engine\Dockerfile') $package
                    if ($LASTEXITCODE) { throw '引擎构建失败。' }
                } else { throw '请使用完整发布包，或使用 -EngineImage 指定可信引擎摘要。' }
            }
            & $docker image inspect $engine --format '{{.Id}}' | Out-Null
            if ($LASTEXITCODE) { throw '引擎镜像校验失败。' }
        }
    }
    if (!$NoHosts) {
        Write-Host '将检查部分授权登录所需的本机回环映射。需要修改 hosts 时，Windows 可能会请求一次管理员确认。'
    }
    $oldRef = $env:SEENZUS_GATEWAY_SERVICE_ENGINE
    try {
        if ($Mode -eq 'service') { $env:SEENZUS_GATEWAY_SERVICE_ENGINE = $EngineImage }
        $raw = & $exe @options
    } finally { $env:SEENZUS_GATEWAY_SERVICE_ENGINE = $oldRef }
    if ($LASTEXITCODE) { throw "安装失败。$raw" }
    $plan = ($raw | ConvertFrom-Json).data
    if ($plan.hosts_warning) { Write-Warning $plan.hosts_warning }
    Write-Host "已安装 $($plan.binary)，启动方式 $($plan.mode)，hosts 处理结果 $($plan.hosts)。"
    $dashboard = 'http://127.0.0.1:9792/'
    if ($plan.dashboard_url -match '^https?://(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$') {
        $dashboard = $plan.dashboard_url + '/'
    }
    $ready = $false
    $deadline = [DateTime]::UtcNow.AddMinutes(8)
    $oldData = $env:SEENZUS_GATEWAY_HOME
    try {
        if ($plan.mode -eq 'service') {
            $env:SEENZUS_GATEWAY_HOME = Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'seenzus-gateway\data'
        }
        while ([DateTime]::UtcNow -lt $deadline) {
            try {
                $page = Invoke-WebRequest -Uri $dashboard -UseBasicParsing -TimeoutSec 4 -MaximumRedirection 0
                if ($page.StatusCode -eq 200 -and $page.Content -match '<title>seenzus-gateway') {
                    & $exe doctor --target local --require-ready --json | Out-Null
                    if ($LASTEXITCODE -eq 0) {
                        $ready = $true
                        break
                    }
                }
            } catch { Write-Verbose '等待本地网关启动。' }
            Start-Sleep -Seconds 2
        }
    } finally { $env:SEENZUS_GATEWAY_HOME = $oldData }
    if (!$ready) { throw '网关已安装，等待就绪超时。保留安装和数据，先查 seenzus-gateway status --target local 和 seenzus-gateway doctor --target local。不要重跑整套安装，就绪后仅补注册所选客户端。' }
    if ($Client) {
        $registration = @('agent','install','--client',$Client.ToLowerInvariant(),'--yes')
        if ($ReadOnly) { $registration += '--read-only' }
        & $exe @registration
        if ($LASTEXITCODE) { throw '网关已启动，Agent 注册失败。' }
        Write-Host "已为 $Client 注册 MCP 和 seenzus-gateway 技能。请重启对应客户端。"
    }
    Write-Host "网关 $($plan.gateway_name) 已就绪。仪表盘 $dashboard"
    Write-Host "在网关主机的交互终端选择数据目录 $($plan.data)，运行 seenzus-gateway owner-code 设置本地密码。运行 seenzus-gateway status --target local 查看局域网入口。"
    Write-Host '卸载请使用同一目录中的 uninstall.ps1 -Yes，并沿用安装时的 -Mode 和 -Client。默认保留数据。'
} finally {
    $env:SEENZUS_GATEWAY_CURRENT_PACKAGE = $oldCurrentPackage
    $env:SEENZUS_GATEWAY_RETAIN_LOCAL_ID = $oldRetainId
    $env:SEENZUS_GATEWAY_INSTALL_ENGINE = $oldInstallEngine
    if ($locked) { $locked.Dispose() }
    if ($download -and (Test-Path -LiteralPath $download)) { Remove-Item -LiteralPath $download }
}
