// 暂存并打包一个目标平台的发布包 kiro-<版本>-<平台>.tar.gz。
//
// 用法：node scripts/stage-release.mjs [--platform <平台>] [--binary <可执行文件>] [--out-dir <目录>]
//
// 参数：
//   --platform  目标平台，省略时取环境变量 PRISM_PLATFORM；取值 macos-arm64、macos-x64、windows-x64、linux-x64
//   --binary    要打包的插件可执行文件，默认是仓库中的 bin/prism-plugin-kiro（windows-x64 为 bin/prism-plugin-kiro.exe）
//   --out-dir   输出目录，默认是仓库根目录下的 release/（已被 .gitignore 忽略）
//
// 输出 <out-dir>/kiro-<版本>-<平台>/（暂存目录，可用 probe.mjs --plugin-dir 探测）与
// <out-dir>/kiro-<版本>-<平台>.tar.gz（平台包）。平台包根目录直接是 pluginbridge-plugin.yaml、package.json、
// README.md、LICENSE 与 bin/ 下该平台的插件可执行文件。平台包不放源码：Hub 从 Release 安装时解压后直接探测并
// 运行 Manifest 的 command；而 Hub 的本地安装（prism plugin install）遇到同时含 go.mod 与 cmd/*-adapter/main.go
// 的包会先执行 go build，用户机器上未必装有 Go。
//
// 打包前按 Manifest 与 package.json 的发布规则校验（同 verify-release.mjs，不含 tag），并确认可执行文件的格式
// 与 CPU 架构符合目标平台（windows-x64 为 PE x64，linux-x64 为 ELF x64，macos-x64 与 macos-arm64 为对应架构的
// Mach-O），避免把其他架构的程序打进平台包。
import { chmod, mkdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import {
  PACKAGE_FILES,
  PLATFORMS,
  archiveName,
  binaryEntryName,
  createTarGz,
  executableProblem,
  fail,
  formatProblems,
  inspectRelease,
  parseOptions,
  platformProblem,
  repoRoot,
  runScript,
  sha256,
  showPath,
  stagedDirName,
} from "./lib/release.mjs";

const USAGE = `用法：node scripts/stage-release.mjs [--platform <平台>] [--binary <可执行文件>] [--out-dir <目录>]
平台：${PLATFORMS.join("、")}`;

await runScript("stage-release", async () => {
  const { values } = parseOptions(process.argv.slice(2), ["platform", "binary", "out-dir"], USAGE);
  const platform = values.platform ?? (process.env.PRISM_PLATFORM || undefined);
  const { info, problems } = await inspectRelease(repoRoot);
  const platformIssue = platformProblem(platform);
  if (platformIssue) problems.push(platformIssue);
  if (problems.length > 0) fail(formatProblems(problems));

  const binaryEntry = binaryEntryName(platform);
  const binaryPath = resolve(values.binary ?? join(repoRoot, binaryEntry));
  const binaryInfo = await stat(binaryPath).catch(() => undefined);
  if (!binaryInfo?.isFile() || binaryInfo.size === 0) {
    fail(`找不到插件可执行文件 ${showPath(binaryPath)}；请先在目标平台上构建：go build -o ${binaryEntry} ./cmd/kiro-adapter`);
  }
  const binary = await readFile(binaryPath);
  const binaryIssue = executableProblem(binary, platform);
  if (binaryIssue) fail(`${showPath(binaryPath)} 不能用于 ${platform} 平台包：${binaryIssue}`);

  // 条目按路径排序；目录与可执行文件的权限为 0755，其他文件为 0644。
  const entries = [
    { name: "bin/", type: "dir", mode: 0o755 },
    { name: binaryEntry, type: "file", mode: 0o755, data: binary },
  ];
  for (const name of PACKAGE_FILES) {
    const data = await readFile(join(repoRoot, name)).catch(() => fail(`仓库根目录缺少平台包需要的 ${name}`));
    entries.push({ name, type: "file", mode: 0o644, data });
  }
  entries.sort((a, b) => (a.name < b.name ? -1 : 1));

  const outDir = resolve(values["out-dir"] ?? join(repoRoot, "release"));
  const stagedDir = join(outDir, stagedDirName(info.version, platform));
  const archivePath = join(outDir, archiveName(info.version, platform));
  await rm(stagedDir, { recursive: true, force: true });
  await rm(archivePath, { force: true });
  await mkdir(stagedDir, { recursive: true });
  for (const entry of entries) {
    const target = join(stagedDir, entry.name);
    if (entry.type === "dir") {
      await mkdir(target, { recursive: true });
      continue;
    }
    await writeFile(target, entry.data);
    await chmod(target, entry.mode);
  }
  const archive = createTarGz(entries);
  await writeFile(archivePath, archive);
  console.log(`已暂存：${showPath(stagedDir)}`);
  console.log(`已打包：${showPath(archivePath)}（${archive.length} 字节，sha256 ${sha256(archive)}）`);
});
