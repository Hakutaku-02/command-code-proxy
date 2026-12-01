<#
.SYNOPSIS
    构建 cmdc-proxy 的便携版与 Windows 11 安装包。

.DESCRIPTION
    - Target = portable：编译便携版 exe（日志写 <exe目录>\logs），输出到 build\portable。
    - Target = setup   ：编译安装版 exe 并用 NSIS 打包成真正的安装程序（.exe 安装包），输出到 build\setup。
    - Target = all     ：两者都做。

    安装版 exe 单独落在 build\staging\installed，最终由 NSIS 打进安装包里；
    build\setup 下只保留安装包本身，避免与可执行文件混淆。

.PARAMETER Target
    all | setup | portable，默认 all。

.PARAMETER Version
    写入安装包与卸载信息的产品版本号，默认取当前日期。
#>
param(
    [ValidateSet("all", "setup", "portable")]
    [string]$Target = "all",

    [string]$Version = (Get-Date -Format "yyyy.MM.dd")
)

$ErrorActionPreference = "Stop"

# 始终锚定到当前脚本所在的代码工作区（兼容 main 与各独立 worktree）
Push-Location $PSScriptRoot
try {
    $buildRoot = Join-Path $PSScriptRoot "build"
    $iconDir = Join-Path $buildRoot "icon"
    $iconRc = Join-Path $iconDir "cmdc-proxy.rc"
    $iconIco = Join-Path $iconDir "cmdc-proxy.ico"

    if (-not (Test-Path $iconRc) -or -not (Test-Path $iconIco)) {
        throw "缺少图标资源输入：$iconRc 或 $iconIco"
    }

    # 把定稿图标编译成 Windows 资源，使 exe 自身带图标。
    # windres 输出到仓库根，文件名后缀 _windows_amd64 让 Go 只在构建 Windows/amd64 时链接。
    $syso = Join-Path $PSScriptRoot "rsrc_windows_amd64.syso"
    $windres = Get-Command windres -ErrorAction SilentlyContinue
    if (-not $windres) {
        throw "未找到 windres，无法生成 exe 图标。请安装 MinGW-w64 并确保 windres 在 PATH 中。"
    }
    Write-Host "[icon] 正在生成 exe 图标资源 -> $syso"
    Push-Location $iconDir
    try {
        & $windres.Source --input=cmdc-proxy.rc --output=$syso --output-format=coff --target=pe-x86-64
        if ($LASTEXITCODE -ne 0) {
            throw "windres 生成图标资源失败"
        }
    }
    finally {
        Pop-Location
    }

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
        return $outExe
    }

    if ($Target -eq "all" -or $Target -eq "portable") {
        Invoke-GatewayBuild -Name "portable" -OutDir (Join-Path $buildRoot "portable") -LdFlags "-H=windowsgui -X cmdc-proxy/internal/config.BuildFlavour=portable" | Out-Null
    }

    if ($Target -eq "all" -or $Target -eq "setup") {
        # 安装版 exe 先落到 staging，再由 NSIS 打包，避免被误当成品发布。
        $stagingDir = Join-Path $buildRoot "staging\installed"
        $installedExe = Invoke-GatewayBuild -Name "setup" -OutDir $stagingDir -LdFlags "-H=windowsgui"

        $makensis = Get-Command makensis -ErrorAction SilentlyContinue
        if (-not $makensis) {
            $candidates = @(
                "$env:ProgramFiles\NSIS\makensis.exe",
                "${env:ProgramFiles(x86)}\NSIS\makensis.exe",
                "C:\DevEnv\NSIS\3.11\Bin\makensis.exe"
            )
            foreach ($c in $candidates) {
                if (Test-Path $c) {
                    $makensis = Get-Item $c
                    break
                }
            }
        }
        if (-not $makensis) {
            throw "未找到 makensis（NSIS）。请安装 NSIS 3.x 并确保 makensis 在 PATH 中，才能生成 Windows 安装包。"
        }

        $nsi = Join-Path $buildRoot "installer\cmdc-proxy.nsi"
        if (-not (Test-Path $nsi)) {
            throw "缺少安装器脚本：$nsi"
        }

        $setupDir = Join-Path $buildRoot "setup"
        New-Item -ItemType Directory -Force -Path $setupDir | Out-Null
        $installerExe = Join-Path $setupDir "cmdc-proxy-setup-$Version.exe"

        Write-Host "[setup] 正在打包安装程序 -> $installerExe"
        & $makensis.Source `
            "/DAPP_VERSION=$Version" `
            "/DSOURCE_EXE=$installedExe" `
            "/DICON_FILE=$iconIco" `
            "/DOUTPUT_EXE=$installerExe" `
            "/V2" `
            $nsi
        if ($LASTEXITCODE -ne 0) {
            throw "makensis 打包安装程序失败"
        }
        if (-not (Test-Path $installerExe)) {
            throw "安装包未生成：$installerExe"
        }

        $size = [math]::Round((Get-Item $installerExe).Length / 1MB, 2)
        Write-Host ("[setup] 完成：{0}（{1} MB）" -f (Split-Path $installerExe -Leaf), $size)
    }
}
finally {
    Pop-Location
}
