// 发布脚本共用的工具：读取并校验 Manifest 与 package.json，平台与 tag 规则，平台包命名，可执行文件格式检查，
// 生成 tar.gz 平台包，以及核对发布目录中的 plugin-release.json 与平台包。只使用 Node 内置模块。
import { createHash } from "node:crypto";
import { realpathSync } from "node:fs";
import { readdir, readFile } from "node:fs/promises";
import { homedir } from "node:os";
import { isAbsolute, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { gzipSync } from "node:zlib";

/** 仓库根目录（本文件所在目录的上两级）。 */
export const repoRoot = resolve(fileURLToPath(new URL("../..", import.meta.url)));

/** 插件 ID，Manifest、package.json 与 adapter.probe 的 plugin_id 都必须是它。 */
export const PLUGIN_ID = "kiro";
export const MANIFEST_FILE = "pluginbridge-plugin.yaml";
export const PACKAGE_FILE = "package.json";
export const RELEASE_METADATA_FILE = "plugin-release.json";
/** Manifest 的 command：bin/ 下的插件可执行文件。Windows 上 Hub 会为没有扩展名的命令补上 .exe。 */
export const EXPECTED_COMMAND = ["./bin/prism-plugin-kiro"];
/** 发布的四个目标平台，与 SDK plugin-release.schema.json 的平台枚举一致。 */
export const PLATFORMS = ["macos-arm64", "macos-x64", "windows-x64", "linux-x64"];
/** 平台包中除可执行文件以外的文件，取自仓库根目录。 */
export const PACKAGE_FILES = ["LICENSE", "README.md", PACKAGE_FILE, MANIFEST_FILE];

// Hub 安装器只接受稳定版本号：三段数字、没有前导零、没有预发布后缀。这里同时拒绝构建元数据（+...），
// 因为版本号会出现在 tag 与平台包文件名中。
const STABLE_SEMVER = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;
// 与官方插件 verify-release.mjs 相同的 Lobe 图标地址规则。
const ICON_URL = /^https:\/\/registry\.npmmirror\.com\/@lobehub\/icons-static-avatar\/latest\/files\/avatars\/[a-z0-9-]+\.webp$/;
const ICON_SVG_URL = /^https:\/\/registry\.npmmirror\.com\/@lobehub\/icons-static-svg\/latest\/files\/icons\/[a-z0-9-]+\.svg$/;

/** 预期内的失败（输入不合规、产物缺失等）：脚本只输出中文原因，不输出调用栈。 */
export class ReleaseError extends Error {}

export function fail(message) {
  throw new ReleaseError(message);
}

/** 运行脚本主体。预期内的失败只输出原因，意外错误输出调用栈；两种情况退出码都为 1。 */
export async function runScript(name, main) {
  try {
    await main();
  } catch (error) {
    if (error instanceof ReleaseError) console.error(`${name}：${error.message}`);
    else console.error(`${name}：意外错误：`, error);
    process.exitCode = 1;
  }
}

/**
 * 解析命令行参数：names 中的选项都带一个取值，写作 --name 值 或 --name=值；至多接受 maxPositionals 个位置参数。
 * -h 或 --help 输出用法后以 0 退出。
 */
export function parseOptions(argv, names, usage, maxPositionals = 0) {
  const values = {};
  const positionals = [];
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "-h" || arg === "--help") {
      console.log(usage);
      process.exit(0);
    }
    if (!arg.startsWith("--")) {
      positionals.push(arg);
      continue;
    }
    const eq = arg.indexOf("=");
    const name = arg.slice(2, eq === -1 ? undefined : eq);
    if (!names.includes(name)) fail(`未知参数 ${arg}\n${usage}`);
    const value = eq === -1 ? argv[++i] : arg.slice(eq + 1);
    if (value === undefined || value === "" || (eq === -1 && value.startsWith("--"))) fail(`参数 --${name} 缺少取值\n${usage}`);
    values[name] = value;
  }
  if (positionals.length > maxPositionals) fail(`多余的参数：${positionals.slice(maxPositionals).join(" ")}\n${usage}`);
  return { values, positionals };
}

/** 把多条问题合成一条错误消息。 */
export function formatProblems(problems) {
  return problems.length === 1 ? problems[0] : `发现 ${problems.length} 处问题：\n${problems.map((p) => `  - ${p}`).join("\n")}`;
}

/**
 * 路径以用户主目录开头时写作 ~，避免在控制台与 CI 日志中写出本机用户名。路径存在时先取真实路径，
 * 因此 Windows 的 8.3 短路径（例如 TEMP 中的 C:\Users\EXAMPL~1）也能识别。
 */
export function displayPath(path) {
  const real = (p) => {
    try {
      return realpathSync.native(p);
    } catch {
      return p;
    }
  };
  const home = homedir() && real(homedir());
  const full = real(path);
  if (!home || full.length < home.length) return full;
  const head = full.slice(0, home.length);
  const same = process.platform === "win32" ? head.toLowerCase() === home.toLowerCase() : head === home;
  const rest = full.slice(home.length);
  return same && (rest === "" || rest[0] === "/" || rest[0] === "\\") ? `~${rest}` : full;
}

/** 输出用的路径：在当前目录之下时写相对路径，否则按 displayPath 处理。 */
export function showPath(path) {
  const rel = relative(process.cwd(), path);
  return rel !== "" && !rel.startsWith("..") && !isAbsolute(rel) ? rel : displayPath(path);
}

export function sha256(bytes) {
  return createHash("sha256").update(bytes).digest("hex");
}

/** 读取 Manifest 文本。hasBom 表示文件以 UTF-8 BOM 开头（返回的 text 已去掉 BOM）。 */
export async function readManifest(path) {
  let bytes;
  try {
    bytes = await readFile(path);
  } catch (error) {
    fail(`无法读取 Manifest ${showPath(path)}：${error.code === "ENOENT" ? "文件不存在" : error.message}`);
  }
  const hasBom = bytes.length >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf;
  return { text: bytes.subarray(hasBom ? 3 : 0).toString("utf8"), hasBom };
}

/** 去掉 YAML 标量两端成对的引号。 */
export function unquote(raw) {
  const quoted = /^(["'])(.*)\1$/.exec(raw);
  return quoted ? quoted[2] : raw;
}

/**
 * 读取 Manifest 的顶层标量字段，读法与 SDK 的发布元数据脚本相同：取以 `<name>:` 开头的行，去掉首尾空白与引号。
 * 返回 { value, raw, count }：raw 是引号未去掉的原文，count 是该字段出现的次数，没有该字段时 value 为 undefined。
 */
export function scalar(text, name) {
  const found = [...text.matchAll(new RegExp(`^${name}:[ \\t]*(.*?)[ \\t]*$`, "gm"))];
  const raw = found[0]?.[1];
  return { value: raw === undefined ? undefined : unquote(raw), raw, count: found.length };
}

/** 读取单行的 command（YAML 流式序列，按 JSON 解析）。不是非空字符串数组时返回 undefined。 */
export function commandOf(text) {
  const raw = scalar(text, "command").raw;
  if (!raw?.startsWith("[")) return undefined;
  try {
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) && parsed.length > 0 && parsed.every((part) => typeof part === "string" && part !== "") ? parsed : undefined;
  } catch {
    return undefined;
  }
}

/**
 * 校验插件目录中的 Manifest 与 package.json，返回 { info, problems }。
 * 检查 SDK schema 与官方校验要求的字段、Plugin_ID、稳定版本号、Lobe 图标地址、command 指向 bin/ 下的插件，
 * 以及 package.json 的 id 与 version 和 Manifest 一致。另外拒绝 BOM、重复键与行内注释，因为 SDK 的发布元数据
 * 脚本按行读取字段，遇到这些情况会读出与 YAML 不同的值。
 */
export async function inspectRelease(dir) {
  const problems = [];
  const check = (ok, message) => {
    if (!ok) problems.push(message);
  };
  const { text, hasBom } = await readManifest(join(dir, MANIFEST_FILE));
  check(!hasBom, "Manifest 以 UTF-8 BOM 开头，SDK 的发布元数据脚本读不到第一行的字段，请去掉 BOM");
  const field = (name, required = true) => {
    const { value, raw, count } = scalar(text, name);
    check(count <= 1, `Manifest 的 ${name} 出现了 ${count} 次`);
    check(!required || Boolean(value), `Manifest 缺少 ${name}`);
    check(!raw || /^["']/.test(raw) || !/\s#/.test(raw), `Manifest 的 ${name} 带有行内注释，SDK 生成发布元数据时会把注释当作字段值`);
    return value || undefined;
  };
  const info = {
    id: field("id"),
    schemaVersion: field("schema_version"),
    displayName: field("display_name"),
    description: field("description", false),
    version: field("version"),
    protocolVersion: field("plugin_protocol_version"),
    minHubVersion: field("min_hub_version"),
    iconURL: field("icon_url"),
    iconSVGURL: field("icon_svg_url"),
    integrationMode: field("integration_mode"),
    transport: field("transport"),
    command: commandOf(text),
  };
  if (info.id) check(info.id === PLUGIN_ID, `Manifest 的 id 为 ${info.id}，应为 ${PLUGIN_ID}`);
  if (info.schemaVersion) check(info.schemaVersion === "1", `Manifest 的 schema_version 为 ${info.schemaVersion}，应为 1`);
  if (info.version) check(STABLE_SEMVER.test(info.version), `Manifest 的 version ${info.version} 不是稳定的 semver（形如 1.2.3，无前导零与后缀）`);
  // schema 要求 plugin_protocol_version 是字符串 "4"，YAML 中不带引号的 4 是整数。
  if (info.protocolVersion) check(/^(["'])4\1$/.test(scalar(text, "plugin_protocol_version").raw), 'Manifest 的 plugin_protocol_version 应为带引号的 "4"');
  if (info.minHubVersion) check(STABLE_SEMVER.test(info.minHubVersion), `Manifest 的 min_hub_version ${info.minHubVersion} 不是稳定的 semver`);
  if (info.iconURL) check(ICON_URL.test(info.iconURL), "Manifest 的 icon_url 必须是 registry.npmmirror.com 上 Lobe 图标库的 HTTPS webp 头像地址");
  if (info.iconSVGURL) check(ICON_SVG_URL.test(info.iconSVGURL), "Manifest 的 icon_svg_url 必须是 registry.npmmirror.com 上 Lobe 图标库的 HTTPS svg 地址");
  if (info.integrationMode) check(info.integrationMode === "protocol-native", `Manifest 的 integration_mode 为 ${info.integrationMode}，应为 protocol-native`);
  if (info.transport) check(info.transport === "process", `Manifest 的 transport 为 ${info.transport}，应为 process`);
  const command = scalar(text, "command");
  check(command.count <= 1, `Manifest 的 command 出现了 ${command.count} 次`);
  check(
    JSON.stringify(info.command) === JSON.stringify(EXPECTED_COMMAND),
    `Manifest 的 command 应为单行的 ${JSON.stringify(EXPECTED_COMMAND)}，实际为 ${command.raw ?? "（缺失）"}`,
  );
  const capabilities = scalar(text, "capabilities").count;
  check(capabilities === 1, capabilities === 0 ? "Manifest 缺少 capabilities" : `Manifest 的 capabilities 出现了 ${capabilities} 次`);

  let pkg;
  try {
    pkg = JSON.parse(await readFile(join(dir, PACKAGE_FILE), "utf8"));
  } catch (error) {
    problems.push(`无法读取 ${PACKAGE_FILE}：${error.code === "ENOENT" ? "文件不存在" : error.message}`);
  }
  if (pkg !== undefined) {
    check(pkg?.id === PLUGIN_ID, `${PACKAGE_FILE} 的 id 为 ${JSON.stringify(pkg?.id)}，应为 "${PLUGIN_ID}"`);
    if (info.version) check(pkg?.version === info.version, `Manifest 的 version ${info.version} 与 ${PACKAGE_FILE} 的 version ${JSON.stringify(pkg?.version)} 不一致`);
  }
  return { info, problems };
}

/** tag 必须是 v<版本>；不一致时返回问题描述。 */
export function tagProblem(tag, version) {
  return tag === `v${version}` ? undefined : `tag ${JSON.stringify(tag)} 与 Manifest 和 ${PACKAGE_FILE} 的版本 ${version} 不一致，应为 v${version}`;
}

/** 平台必须是四个目标平台之一；不合法时返回问题描述。 */
export function platformProblem(platform) {
  if (PLATFORMS.includes(platform)) return undefined;
  const expected = `应为 ${PLATFORMS.join("、")} 之一（用 --platform 或环境变量 PRISM_PLATFORM 指定）`;
  return platform ? `平台 ${JSON.stringify(platform)} 不是目标平台，${expected}` : `没有指定平台，${expected}`;
}

/** 平台包文件名：kiro-<版本>-<平台>.tar.gz。 */
export function archiveName(version, platform) {
  return `${PLUGIN_ID}-${version}-${platform}.tar.gz`;
}

/** 暂存目录名：kiro-<版本>-<平台>。 */
export function stagedDirName(version, platform) {
  return `${PLUGIN_ID}-${version}-${platform}`;
}

/** 平台包内插件可执行文件的路径：bin/prism-plugin-kiro，windows-x64 为 bin/prism-plugin-kiro.exe。 */
export function binaryEntryName(platform) {
  return EXPECTED_COMMAND[0].replace(/^\.\//, "") + (platform === "windows-x64" ? ".exe" : "");
}

// 每个平台要求的可执行文件格式与 CPU 架构。
const EXECUTABLE_KINDS = {
  "macos-arm64": { format: "Mach-O", arch: "arm64" },
  "macos-x64": { format: "Mach-O", arch: "x64" },
  "windows-x64": { format: "PE", arch: "x64" },
  "linux-x64": { format: "ELF", arch: "x64" },
};
const PE_MACHINES = { 0x8664: "x64", 0xaa64: "arm64", 0x14c: "x86" };
const ELF_MACHINES = { 62: "x64", 183: "arm64", 3: "x86" };
const MACHO_CPUS = { 0x01000007: "x64", 0x0100000c: "arm64" };

/** 从文件头识别可执行文件的格式（PE、ELF、64 位 Mach-O）与 CPU 架构。 */
export function describeExecutable(bytes) {
  if (bytes.length >= 0x40 && bytes[0] === 0x4d && bytes[1] === 0x5a) {
    const pe = bytes.readUInt32LE(0x3c);
    if (pe + 6 <= bytes.length && bytes.readUInt32BE(pe) === 0x50450000) {
      const machine = bytes.readUInt16LE(pe + 4);
      return { format: "PE", arch: PE_MACHINES[machine] ?? `machine 0x${machine.toString(16)}` };
    }
  }
  if (bytes.length >= 20 && bytes.readUInt32BE(0) === 0x7f454c46) {
    const machine = bytes[5] === 2 ? bytes.readUInt16BE(18) : bytes.readUInt16LE(18);
    return { format: "ELF", arch: ELF_MACHINES[machine] ?? `e_machine ${machine}` };
  }
  if (bytes.length >= 8 && bytes.readUInt32LE(0) === 0xfeedfacf) {
    const cpu = bytes.readUInt32LE(4);
    return { format: "Mach-O", arch: MACHO_CPUS[cpu] ?? `cputype 0x${cpu.toString(16)}` };
  }
  return { format: "无法识别的格式", arch: "" };
}

/** 可执行文件的格式或架构与平台不符时返回问题描述，例如 macos-x64 的包里放了 arm64 的程序。 */
export function executableProblem(bytes, platform) {
  const want = EXECUTABLE_KINDS[platform];
  const got = describeExecutable(bytes);
  if (got.format === want.format && got.arch === want.arch) return undefined;
  return `应为 ${want.format} ${want.arch} 可执行文件，实际为 ${`${got.format} ${got.arch}`.trim()}`;
}

/**
 * 生成 gzip 压缩的 ustar 归档。entries 按给定顺序写入，每项为 { name, type: "file" | "dir", mode, data }；
 * 目录名以 / 结尾。归档只含相对路径的普通文件与目录，属主记为 0、不记录用户名，也没有 PAX 扩展头与
 * macOS 的 ._ 附属文件，Hub 的安装器（Go archive/tar）与 GNU tar、bsdtar 都能直接解压。
 */
export function createTarGz(entries, mtime = Math.floor(Date.now() / 1000)) {
  const blocks = [];
  for (const entry of entries) {
    const data = entry.type === "dir" ? Buffer.alloc(0) : Buffer.from(entry.data);
    blocks.push(tarHeader(entry, data.length, mtime));
    if (data.length > 0) blocks.push(data, Buffer.alloc((512 - (data.length % 512)) % 512));
  }
  blocks.push(Buffer.alloc(1024)); // 两个全零块表示归档结束
  return gzipSync(Buffer.concat(blocks), { level: 9 });
}

function tarHeader({ name, type, mode }, size, mtime) {
  const header = Buffer.alloc(512);
  const nameBytes = Buffer.from(name, "utf8");
  if (nameBytes.length === 0 || nameBytes.length > 100 || name.startsWith("/") || name.includes("\\") || name.split("/").includes("..")) {
    throw new Error(`归档内路径不合法：${name}`);
  }
  if ((type === "dir") !== name.endsWith("/")) throw new Error(`归档内目录名必须以 / 结尾、文件名不能以 / 结尾：${name}`);
  nameBytes.copy(header, 0);
  writeOctal(header, 100, 8, mode);
  writeOctal(header, 108, 8, 0); // uid
  writeOctal(header, 116, 8, 0); // gid
  writeOctal(header, 124, 12, size);
  writeOctal(header, 136, 12, mtime);
  header.fill(0x20, 148, 156); // 计算校验和时，校验和字段按 8 个空格计
  header.write(type === "dir" ? "5" : "0", 156, "latin1");
  header.write("ustar\u000000", 257, "latin1"); // magic "ustar\0" 与 version "00"
  writeOctal(header, 329, 8, 0); // devmajor
  writeOctal(header, 337, 8, 0); // devminor
  let sum = 0;
  for (const byte of header) sum += byte;
  header.write(`${sum.toString(8).padStart(6, "0")}\u0000 `, 148, "latin1");
  return header;
}

function writeOctal(buffer, offset, length, value) {
  const digits = value.toString(8).padStart(length - 1, "0");
  if (digits.length > length - 1) throw new Error(`数值 ${value} 超出 tar 头字段的长度`);
  buffer.write(`${digits}\u0000`, offset, "latin1");
}

/**
 * 核对发布目录：plugin-release.json 的身份与展示字段和 Manifest 一致；assets 恰好覆盖四个平台，文件名为
 * kiro-<版本>-<平台>.tar.gz，sha256 与 size_bytes 与目录中的文件一致；supported_platforms 恰为四个平台；
 * 目录中没有平台包与 plugin-release.json 以外的条目。返回 { problems, rows }，rows 为各平台包的摘要。
 */
export async function inspectArtifacts(dir, info) {
  const problems = [];
  const rows = [];
  let metadata;
  try {
    metadata = JSON.parse(await readFile(join(dir, RELEASE_METADATA_FILE), "utf8"));
  } catch (error) {
    return { problems: [`无法读取 ${RELEASE_METADATA_FILE}：${error.code === "ENOENT" ? "文件不存在" : error.message}`], rows };
  }
  if (metadata === null || typeof metadata !== "object" || Array.isArray(metadata)) {
    return { problems: [`${RELEASE_METADATA_FILE} 不是 JSON 对象`], rows };
  }
  const expectedFields = {
    plugin_id: info.id,
    version: info.version,
    display_name: info.displayName,
    description: info.description ?? "",
    icon_url: info.iconURL,
    icon_svg_url: info.iconSVGURL,
    plugin_protocol_version: info.protocolVersion,
    min_hub_version: info.minHubVersion,
  };
  for (const [key, want] of Object.entries(expectedFields)) {
    if (metadata[key] !== want) problems.push(`${RELEASE_METADATA_FILE} 的 ${key} 为 ${JSON.stringify(metadata[key])}，与 Manifest 的 ${JSON.stringify(want)} 不一致`);
  }

  const expectedNames = new Map(PLATFORMS.map((platform) => [platform, archiveName(info.version, platform)]));
  if (!Array.isArray(metadata.assets)) problems.push(`${RELEASE_METADATA_FILE} 缺少 assets 数组`);
  const seen = new Set();
  for (const asset of Array.isArray(metadata.assets) ? metadata.assets : []) {
    const platform = asset?.platform;
    if (!expectedNames.has(platform)) {
      problems.push(`assets 中有无效的平台 ${JSON.stringify(platform)}`);
      continue;
    }
    if (seen.has(platform)) {
      problems.push(`assets 中平台 ${platform} 出现了不止一次`);
      continue;
    }
    seen.add(platform);
    const filename = expectedNames.get(platform);
    if (asset.filename !== filename) {
      problems.push(`平台 ${platform} 的 filename 为 ${JSON.stringify(asset.filename)}，应为 ${filename}`);
      continue;
    }
    let bytes;
    try {
      bytes = await readFile(join(dir, filename));
    } catch {
      problems.push(`发布目录中没有 ${filename}`);
      continue;
    }
    const digest = sha256(bytes);
    if (asset.size_bytes !== bytes.length) problems.push(`${filename} 的 size_bytes 为 ${JSON.stringify(asset.size_bytes)}，实际为 ${bytes.length} 字节`);
    if (asset.sha256 !== digest) problems.push(`${filename} 的 sha256 与文件内容不符`);
    rows.push({ platform, filename, size: bytes.length, sha256: digest });
  }
  const missing = PLATFORMS.filter((platform) => !seen.has(platform));
  if (missing.length > 0) problems.push(`assets 缺少平台包：${missing.join("、")}`);

  const supported = metadata.supported_platforms;
  const supportedOK = Array.isArray(supported) && supported.length === PLATFORMS.length && PLATFORMS.every((platform) => supported.includes(platform));
  if (!supportedOK) problems.push(`supported_platforms 应恰好是 ${PLATFORMS.join("、")}，实际为 ${JSON.stringify(supported)}`);

  const allowed = new Set([...expectedNames.values(), RELEASE_METADATA_FILE]);
  const extra = (await readdir(dir)).filter((name) => !allowed.has(name)).sort();
  if (extra.length > 0) problems.push(`发布目录中有平台包与 ${RELEASE_METADATA_FILE} 以外的条目：${extra.join("、")}`);

  rows.sort((a, b) => PLATFORMS.indexOf(a.platform) - PLATFORMS.indexOf(b.platform));
  return { problems, rows };
}
