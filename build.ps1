param(
    [ValidateSet("all", "setup", "portable")]
    [string]$Target = "all"
)

$ErrorActionPreference = "Stop"

# 始终锚定到当前脚本所在的代码工作区（兼容 main 与各独立 worktree）
Push-Location $PSScriptRoot
try {
    $buildRoot = Join-Path $PSScriptRoot "build"

    function Invoke-GatewayBuild {
        param(
            [string]$Name,
            [string]$OutDir,
            [string]$LdFlags
        )
        New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
        $outExe = Join-Path $OutDir "cmdc-proxy.exe"
        Write-Host "[$Name] 正在编译 -> $outExe"
        & go build "-ldflags=$LdFlags" -o $outExe .
        if ($LASTEXITCODE -ne 0) {
            throw "[$Name] 编译失败（若提示拒绝访问，请先退出正在运行的 cmdc-proxy.exe）"
        }
    }

    if ($Target -eq "all" -or $Target -eq "setup") {
        Invoke-GatewayBuild -Name "setup" -OutDir (Join-Path $buildRoot "setup") -LdFlags "-H=windowsgui"
    }
    if ($Target -eq "all" -or $Target -eq "portable") {
        Invoke-GatewayBuild -Name "portable" -OutDir (Join-Path $buildRoot "portable") -LdFlags "-H=windowsgui -X cmdc-proxy/internal/config.BuildFlavour=portable"
    }
}
finally {
    Pop-Location
}
