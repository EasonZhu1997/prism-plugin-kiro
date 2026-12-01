#!/usr/bin/env bash
# prism-plugin-kiro 一致性套件的 bash 便捷入口：只调用 go run ./conformance/runner，参数原样透传。
# 三个平台的统一命令是在仓库根目录运行 go run ./conformance/runner。本脚本先切换到仓库根目录，因此参数中的
# 相对路径相对于仓库根目录。退出码即 go run 的退出码：0 表示全部通过，非 0 表示有步骤失败（原因见输出）。
#
# 用法：conformance/run.sh [-plugin-pkg <Go 包> | -plugin <插件可执行文件>] [-timeout 3m]
set -euo pipefail

command -v go >/dev/null 2>&1 || { echo "run.sh：找不到 go 命令，请先安装 Go 并把它加入 PATH" >&2; exit 2; }
cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec go run ./conformance/runner "$@"
