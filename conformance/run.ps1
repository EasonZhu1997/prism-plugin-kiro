# prism-plugin-kiro 一致性套件的 PowerShell 便捷入口：只调用 go run ./conformance/runner，参数原样透传。
# 三个平台的统一命令是在仓库根目录运行 go run ./conformance/runner。本脚本先切换到仓库根目录，因此参数中的
# 相对路径相对于仓库根目录。退出码即 go run 的退出码：0 表示全部通过，非 0 表示有步骤失败（原因见输出）。
#
# 用法：pwsh -File conformance/run.ps1 [-plugin-pkg <Go 包> | -plugin <插件可执行文件>] [-timeout 3m]
# Windows PowerShell 5.1 未放开脚本执行策略时：powershell -ExecutionPolicy Bypass -File conformance\run.ps1 ...
# 本文件以带 BOM 的 UTF-8 保存，Windows PowerShell 5.1 才能正确读取其中的中文。

if (-not (Get-Command go -CommandType Application -ErrorAction SilentlyContinue)) {
    [Console]::Error.WriteLine('run.ps1：找不到 go 命令，请先安装 Go 并把它加入 PATH')
    exit 2
}
Push-Location -LiteralPath (Split-Path -Parent $PSScriptRoot)
try {
    & go run ./conformance/runner @args
    $code = $LASTEXITCODE
} finally {
    Pop-Location
}
exit $code
