// 本地预演发布元数据：运行 go.mod 锁定版本 SDK 自带的 node/scripts/create-release-metadata.mjs，
// 即发布工作流中 SDK actions/create-release-metadata 执行的同一个脚本，在产物目录中生成 plugin-release.json。
// SDK 要求插件不要自行维护元数据生成器，所以这里只负责定位并调用 SDK 的脚本，不复制它的逻辑。
//
// 用法：node scripts/create-release-metadata.mjs [产物目录] [Manifest]
//
// 参数与 action 的输入 artifacts、manifest 相同：产物目录默认是仓库根目录下的 release-artifacts，Manifest
// 默认是仓库根目录的 pluginbridge-plugin.yaml；命令行给出的相对路径按当前目录解析。产物目录中必须恰好有
// 四个平台包 kiro-<版本>-<平台>.tar.gz（由 SDK 脚本检查）。生成之后可用
// node scripts/verify-release.mjs --artifacts <产物目录> 核对。
//
// SDK 目录由 go list -m -f {{.Dir}} github.com/Rokid-Prism/prism-plugin-sdk 从 Go 模块缓存取得（设置
// GOWORK=off），模块还没有下载时先执行 go mod download；与 conformance/validate_manifest 定位 SDK 的方式相同。
import { spawn, spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { join, resolve } from "node:path";
import { MANIFEST_FILE, displayPath, fail, parseOptions, repoRoot, runScript } from "./lib/release.mjs";

const USAGE = "用法：node scripts/create-release-metadata.mjs [产物目录] [Manifest]";
const SDK_MODULE = "github.com/Rokid-Prism/prism-plugin-sdk";

await runScript("create-release-metadata", async () => {
  const { positionals } = parseOptions(process.argv.slice(2), [], USAGE, 2);
  const artifacts = positionals[0] === undefined ? join(repoRoot, "release-artifacts") : resolve(positionals[0]);
  const manifest = positionals[1] === undefined ? join(repoRoot, MANIFEST_FILE) : resolve(positionals[1]);
  const script = join(lockedSDKDir(), "node", "scripts", "create-release-metadata.mjs");
  if (!existsSync(script)) fail(`锁定版本的 SDK 中没有 ${displayPath(script)}`);
  const code = await new Promise((resolveExit, rejectExit) => {
    const child = spawn(process.execPath, [script, artifacts, manifest], { cwd: repoRoot, stdio: "inherit" });
    child.once("error", rejectExit);
    child.once("close", (status, signal) => resolveExit(signal ? signal : status));
  });
  if (code !== 0) fail(`SDK 的发布元数据脚本没有成功（${typeof code === "string" ? `信号 ${code}` : `退出码 ${code}`}）`);
});

/** 返回 go.mod 锁定版本的 SDK 在 Go 模块缓存中的目录。 */
function lockedSDKDir() {
  const dir = goListSDKDir();
  if (dir) return dir;
  const download = go(["mod", "download", SDK_MODULE]);
  if (download.status !== 0) fail(`go mod download ${SDK_MODULE} 失败：${download.output}`);
  return goListSDKDir() || fail(`下载后 go list 仍未给出 ${SDK_MODULE} 的目录`);
}

function goListSDKDir() {
  const result = go(["list", "-m", "-f", "{{.Dir}}", SDK_MODULE]);
  if (result.status !== 0) fail(`go list -m ${SDK_MODULE} 失败：${result.output}`);
  return result.stdout.trim();
}

/** 在仓库目录运行 go 子命令。设置 GOWORK=off，避免外层目录的 go.work 把 SDK 换成本机的其他 checkout。 */
function go(args) {
  const result = spawnSync("go", args, { cwd: repoRoot, env: { ...process.env, GOWORK: "off" }, encoding: "utf8", windowsHide: true });
  if (result.error) fail(`无法运行 go 命令：${result.error.message}（本地预演需要安装 Go，并在仓库目录中运行）`);
  return { status: result.status, stdout: result.stdout, output: `${result.stderr}${result.stdout}`.trim() };
}
