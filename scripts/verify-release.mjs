// 发布前校验 Manifest、package.json、tag 与平台，任何一项不合规都以退出码 1 结束。
//
// 用法：
//   node scripts/verify-release.mjs [--tag <tag>] [--platform <平台>] [--plugin-dir <目录>]
//   node scripts/verify-release.mjs --artifacts <发布目录> [--tag <tag>] [--plugin-dir <目录>]
//
// 第一种用于发布工作流的各平台构建：检查 Manifest 的必填字段（schema 必填项、schema_version 1、协议 "4"、
// 稳定的 min_hub_version、两个 Lobe 图标地址）、Plugin_ID 为 kiro、command 指向 bin/prism-plugin-kiro、
// Manifest 与 package.json 的 id 和版本一致、tag 为 v<版本>，以及平台是四个目标平台之一。
// 第二种（--artifacts）用于发布工作流汇总平台包之后：在上述 Manifest、package.json 与 tag 检查之外，核对
// 发布目录中的 plugin-release.json 恰好列出四个平台包，文件名为 kiro-<版本>-<平台>.tar.gz，sha256 与
// size_bytes 与目录中的文件一致，且目录中没有其他条目。SDK 的 plugin-release.schema.json 只要求至少一个
// asset，四个平台是否齐全由这里确认。
//
// 参数：
//   --tag         要核对的 tag；省略时，若 GITHUB_REF_TYPE 为 tag 则取 GITHUB_REF_NAME，否则不检查 tag
//   --platform    目标平台，省略时取环境变量 PRISM_PLATFORM；不带 --artifacts 时必须给出
//   --plugin-dir  含 pluginbridge-plugin.yaml 与 package.json 的目录，默认是仓库根目录
//   --artifacts   含四个平台包与 plugin-release.json 的发布目录
import { resolve } from "node:path";
import {
  PLATFORMS,
  fail,
  formatProblems,
  inspectArtifacts,
  inspectRelease,
  parseOptions,
  platformProblem,
  repoRoot,
  runScript,
  showPath,
  tagProblem,
} from "./lib/release.mjs";

const USAGE = `用法：
  node scripts/verify-release.mjs [--tag <tag>] [--platform <平台>] [--plugin-dir <目录>]
  node scripts/verify-release.mjs --artifacts <发布目录> [--tag <tag>] [--plugin-dir <目录>]
平台：${PLATFORMS.join("、")}`;

await runScript("verify-release", async () => {
  const { values } = parseOptions(process.argv.slice(2), ["tag", "platform", "plugin-dir", "artifacts"], USAGE);
  const pluginDir = resolve(values["plugin-dir"] ?? repoRoot);
  const tag = values.tag ?? (process.env.GITHUB_REF_TYPE === "tag" ? process.env.GITHUB_REF_NAME ?? "" : undefined);
  const platform = values.platform ?? (process.env.PRISM_PLATFORM || undefined);
  const artifacts = values.artifacts === undefined ? undefined : resolve(values.artifacts);

  const { info, problems } = await inspectRelease(pluginDir);
  // Manifest 或 package.json 有问题时，平台包的预期文件名与字段不可信，不再核对发布目录。
  const manifestOK = problems.length === 0;
  if (tag !== undefined && info.version) {
    const problem = tagProblem(tag, info.version);
    if (problem) problems.push(problem);
  }
  // 汇总阶段不在某个平台上运行，只有显式给出平台时才检查。
  if (artifacts === undefined || platform !== undefined) {
    const problem = platformProblem(platform);
    if (problem) problems.push(problem);
  }
  let rows = [];
  if (artifacts !== undefined && manifestOK) {
    const result = await inspectArtifacts(artifacts, info);
    problems.push(...result.problems);
    rows = result.rows;
  }
  if (problems.length > 0) fail(formatProblems(problems));

  const scope = [tag === undefined ? "未检查 tag（不是 tag 触发，也没有传 --tag）" : `tag ${tag}`];
  if (platform !== undefined) scope.push(`平台 ${platform}`);
  console.log(`发布校验通过：${info.id} ${info.version}，${scope.join("，")}`);
  if (artifacts !== undefined) {
    console.log(`${showPath(artifacts)} 中的 plugin-release.json 与四个平台包一致：`);
    for (const row of rows) console.log(`  ${row.platform.padEnd(12)} ${row.filename.padEnd(32)} ${String(row.size).padStart(10)} 字节  sha256 ${row.sha256}`);
  }
});
