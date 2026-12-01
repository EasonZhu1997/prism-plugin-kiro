// 协议探针：像 Hub 一样启动已构建的插件，经 stdio 发送一次 adapter.probe，确认响应成功且 plugin_id 为 kiro，
// 再关闭 stdin，确认插件在期限内以退出码 0 结束。期间 stdout 的每一行都必须是 PluginBridge 消息。
//
// 用法：node scripts/probe.mjs [--plugin-dir <目录>]
//
// 参数：
//   --plugin-dir  插件根目录（含 pluginbridge-plugin.yaml 与 bin/），默认是仓库根目录；也可以指向
//                 stage-release.mjs 暂存的目录或解压后的平台包
//
// 可执行文件取自 Manifest 的 command，相对路径按插件根目录解析；与 Hub 相同，Windows 上命令没有扩展名时补 .exe。
// 插件进程继承当前环境，并像 Hub 一样设置 PRISM_PLUGIN_PROTOCOL_VERSION=4。
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { extname, isAbsolute, join, relative, resolve } from "node:path";
import {
  MANIFEST_FILE,
  PLUGIN_ID,
  ReleaseError,
  commandOf,
  fail,
  parseOptions,
  readManifest,
  repoRoot,
  runScript,
  scalar,
  showPath,
} from "./lib/release.mjs";

const USAGE = "用法：node scripts/probe.mjs [--plugin-dir <目录>]";
const REQUEST_ID = "release-probe";
const RESPONSE_TIMEOUT_MS = 15_000;
// 插件在 stdin 关闭后要在 5 秒内结束 Kiro CLI 进程并退出，这里多留一些余量。
const EXIT_TIMEOUT_MS = 10_000;
const STDERR_TAIL_CHARS = 4000;

await runScript("probe", async () => {
  const { values } = parseOptions(process.argv.slice(2), ["plugin-dir"], USAGE);
  const pluginDir = resolve(values["plugin-dir"] ?? repoRoot);
  const { text } = await readManifest(join(pluginDir, MANIFEST_FILE));
  const id = scalar(text, "id").value;
  if (id !== PLUGIN_ID) fail(`Manifest 的 id 为 ${id ?? "（缺失）"}，应为 ${PLUGIN_ID}`);
  const command = commandOf(text);
  if (!command) fail("Manifest 的 command 必须是单行的非空字符串数组");

  let executable = command[0];
  if (/[\\/]/.test(executable) && !isAbsolute(executable)) executable = resolve(pluginDir, executable);
  if (process.platform === "win32" && extname(executable) === "") executable += ".exe";
  if (isAbsolute(executable) && !existsSync(executable)) {
    const hint = pluginDir === repoRoot ? `；请先构建：go build -o ${relative(repoRoot, executable).replaceAll("\\", "/")} ./cmd/kiro-adapter` : "";
    fail(`找不到插件可执行文件 ${showPath(executable)}${hint}`);
  }

  const { response, code } = await probe(executable, command.slice(1), pluginDir);
  const payload = response.payload;
  const diagnostics = payload.diagnostics?.state ? `，诊断 ${payload.diagnostics.state}${payload.diagnostics.code ? `/${payload.diagnostics.code}` : ""}` : "";
  console.log(`协议探针通过：${showPath(executable)} 返回 plugin_id=${payload.plugin_id}，available=${payload.available === true}${diagnostics}；关闭 stdin 后以退出码 ${code} 结束`);
});

/** 启动插件并完成一次 adapter.probe。成功时返回 { response, code }，失败时抛出 ReleaseError。 */
function probe(executable, args, cwd) {
  return new Promise((resolveProbe, rejectProbe) => {
    const child = spawn(executable, args, {
      cwd,
      env: { ...process.env, PRISM_PLUGIN_PROTOCOL_VERSION: "4" },
      stdio: ["pipe", "pipe", "pipe"],
      windowsHide: true,
    });
    let stderr = "";
    let pending = ""; // stdout 中还没有遇到换行的部分
    let response;
    let exited; // 进程的退出信息；stdout 与 stderr 可能晚于进程退出才关闭
    let settled = false;
    let responseTimer;
    let exitTimer;

    const finish = (error, value) => {
      if (settled) return;
      settled = true;
      clearTimeout(responseTimer);
      clearTimeout(exitTimer);
      if (!error) {
        resolveProbe(value);
        return;
      }
      // 失败时结束插件并关闭管道，避免本脚本被仍在运行的插件或其子进程拖住。
      if (child.exitCode === null && child.signalCode === null) child.kill();
      child.stdin.destroy();
      child.stdout.destroy();
      child.stderr.destroy();
      rejectProbe(error);
    };
    const failWith = (message) => {
      const tail = stderr.trim() ? `\n插件 stderr 的最后部分：\n${stderr.trimEnd()}` : "";
      finish(new ReleaseError(`${message}${tail}`));
    };
    const describeExit = ({ code, signal }) => (signal ? `信号 ${signal}` : `退出码 ${code}`);

    const handleLine = (line) => {
      if (line.trim() === "") return;
      let message;
      try {
        message = JSON.parse(line);
      } catch {
        message = undefined;
      }
      if (message === null || typeof message !== "object" || Array.isArray(message)) {
        failWith(`stdout 出现了不是 PluginBridge 消息的输出：${line.slice(0, 200)}`);
        return;
      }
      if ("event" in message) return; // 事件不是本次请求的响应
      if (response !== undefined) {
        failWith(`stdout 出现了多余的响应：${line.slice(0, 200)}`);
        return;
      }
      if (message.id !== REQUEST_ID) {
        failWith(`响应的 id 应为 ${REQUEST_ID}：${line.slice(0, 200)}`);
        return;
      }
      if (message.ok !== true) {
        failWith(`adapter.probe 返回失败：${JSON.stringify(message.error ?? null)}`);
        return;
      }
      if (message.payload === null || typeof message.payload !== "object") {
        failWith("adapter.probe 的响应缺少 payload");
        return;
      }
      if (message.payload.plugin_id !== PLUGIN_ID) {
        failWith(`adapter.probe 返回的 plugin_id 为 ${JSON.stringify(message.payload.plugin_id)}，应为 "${PLUGIN_ID}"`);
        return;
      }
      response = message;
      clearTimeout(responseTimer);
      // 收到响应之后才关闭 stdin：插件读到 EOF 会取消仍在处理的请求。
      child.stdin.end();
      exitTimer = setTimeout(() => {
        failWith(
          exited
            ? `插件已退出（${describeExit(exited)}），但 stdout 或 stderr 在 ${EXIT_TIMEOUT_MS / 1000} 秒内仍未关闭（可能有子进程继承了这些管道）`
            : `关闭 stdin 后插件没有在 ${EXIT_TIMEOUT_MS / 1000} 秒内退出`,
        );
      }, EXIT_TIMEOUT_MS);
    };

    child.on("error", (error) => failWith(`无法启动插件：${error.message}`));
    // 插件提前退出时写 stdin 会失败（EPIPE），结果以退出事件为准。
    child.stdin.on("error", () => {});
    child.stderr.setEncoding("utf8");
    child.stderr.on("data", (chunk) => {
      stderr = (stderr + chunk).slice(-STDERR_TAIL_CHARS);
    });
    child.stdout.setEncoding("utf8");
    child.stdout.on("data", (chunk) => {
      pending += chunk;
      for (let newline = pending.indexOf("\n"); newline !== -1 && !settled; newline = pending.indexOf("\n")) {
        const line = pending.slice(0, newline);
        pending = pending.slice(newline + 1);
        handleLine(line);
      }
    });
    child.on("exit", (code, signal) => {
      exited = { code, signal };
    });
    // close 在进程退出且 stdio 全部关闭之后触发，此时 stdout 已经读完。
    child.on("close", (code, signal) => {
      const status = exited ?? { code, signal };
      if (pending.trim() !== "") failWith(`stdout 的最后一行没有以换行结尾：${pending.slice(0, 200)}`);
      else if (response === undefined) failWith(`插件在响应 adapter.probe 之前就结束了（${describeExit(status)}）`);
      else if (status.code !== 0) failWith(`关闭 stdin 后插件没有正常退出（${describeExit(status)}）`);
      else finish(undefined, { response, code: status.code });
    });

    responseTimer = setTimeout(() => {
      const partial = pending.trim() ? `（stdout 中有未以换行结尾的输出：${pending.slice(0, 200)}）` : "";
      failWith(`${RESPONSE_TIMEOUT_MS / 1000} 秒内没有收到 adapter.probe 的响应${partial}`);
    }, RESPONSE_TIMEOUT_MS);
    child.stdin.write(`${JSON.stringify({ id: REQUEST_ID, method: "adapter.probe", params: {} })}\n`);
  });
}
