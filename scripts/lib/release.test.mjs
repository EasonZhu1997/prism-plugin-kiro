// 发布脚本共用工具的测试。运行：node --test scripts/lib/release.test.mjs
import assert from "node:assert/strict";
import { randomBytes, randomInt } from "node:crypto";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { gunzipSync } from "node:zlib";
import {
  MANIFEST_FILE,
  PACKAGE_FILE,
  PLATFORMS,
  RELEASE_METADATA_FILE,
  archiveName,
  binaryEntryName,
  createTarGz,
  executableProblem,
  inspectArtifacts,
  inspectRelease,
  platformProblem,
  repoRoot,
  sha256,
  tagProblem,
} from "./release.mjs";

const tempRoot = await mkdtemp(join(tmpdir(), "kiro-release-test-"));
after(() => rm(tempRoot, { recursive: true, force: true }));
const tempDir = () => mkdtemp(join(tempRoot, "case-"));

const manifestText = await readFile(join(repoRoot, MANIFEST_FILE), "utf8");
const packageText = await readFile(join(repoRoot, PACKAGE_FILE), "utf8");

/** 把改动后的 Manifest 与 package.json 写到临时目录并校验。 */
async function problemsOf(editManifest = (text) => text, editPackage = (text) => text) {
  const dir = await tempDir();
  await writeFile(join(dir, MANIFEST_FILE), editManifest(manifestText));
  await writeFile(join(dir, PACKAGE_FILE), editPackage(packageText));
  return (await inspectRelease(dir)).problems;
}

test("仓库的 Manifest 与 package.json 符合发布规则", async () => {
  const { info, problems } = await inspectRelease(repoRoot);
  assert.deepEqual(problems, []);
  assert.equal(info.id, "kiro");
  assert.match(info.version, /^\d+\.\d+\.\d+$/);
});

test("Manifest 或 package.json 不合规时报告具体问题", async () => {
  const cases = [
    [(m) => m, (p) => p.replace(/"version": "[^"]+"/, '"version": "9.9.9"'), /与 package.json 的 version "9\.9\.9" 不一致/],
    [(m) => m, (p) => p.replace(/"id": "kiro"/, '"id": "other"'), /package\.json 的 id/],
    [(m) => `\ufeff${m}`, (p) => p, /BOM/],
    [(m) => m.replace(/^version: (.+)$/m, "version: $1 # 注释"), (p) => p, /version 带有行内注释/],
    [(m) => `${m}version: 0.1.0\n`, (p) => p, /version 出现了 2 次/],
    [(m) => m.replace(/^plugin_protocol_version: .+$/m, "plugin_protocol_version: 4"), (p) => p, /带引号的 "4"/],
    [(m) => m.replace(/^icon_url: https:/m, "icon_url: http:"), (p) => p, /icon_url/],
    [(m) => m.replace(/^command: .+$/m, 'command: ["./bin/other"]'), (p) => p, /command 应为/],
    [(m) => m.replace(/^min_hub_version: .+$/m, "min_hub_version: 0.1.24-beta"), (p) => p, /min_hub_version/],
    [(m) => m.replace(/^version: .+$/m, "version: 0.1.0-rc.1"), (p) => p.replace(/"version": "[^"]+"/, '"version": "0.1.0-rc.1"'), /不是稳定的 semver/],
    [(m) => m.replace(/^display_name: .+\n/m, ""), (p) => p, /缺少 display_name/],
  ];
  for (const [editManifest, editPackage, expected] of cases) {
    const problems = await problemsOf(editManifest, editPackage);
    assert.ok(problems.some((problem) => expected.test(problem)), `应报告 ${expected}，实际为 ${JSON.stringify(problems)}`);
  }
  // CRLF 换行不影响读取。
  assert.deepEqual(await problemsOf((m) => m.replaceAll("\n", "\r\n")), []);
});

test("tag 必须为 v<版本>，平台必须是四个目标平台之一", () => {
  assert.equal(tagProblem("v0.1.0", "0.1.0"), undefined);
  for (const tag of ["v0.1.1", "0.1.0", "v0.1.0-rc.1", ""]) assert.ok(tagProblem(tag, "0.1.0"), tag);
  for (const platform of PLATFORMS) assert.equal(platformProblem(platform), undefined);
  for (const platform of [undefined, "", "windows-arm64", "darwin-arm64"]) assert.ok(platformProblem(platform), String(platform));
  assert.equal(archiveName("0.1.0", "windows-x64"), "kiro-0.1.0-windows-x64.tar.gz");
  assert.equal(binaryEntryName("windows-x64"), "bin/prism-plugin-kiro.exe");
  assert.equal(binaryEntryName("linux-x64"), "bin/prism-plugin-kiro");
});

test("按文件头识别可执行文件的格式与架构", () => {
  const pe = (machine) => {
    const bytes = Buffer.alloc(0x100);
    bytes.write("MZ", 0, "latin1");
    bytes.writeUInt32LE(0x80, 0x3c);
    bytes.write("PE\0\0", 0x80, "latin1");
    bytes.writeUInt16LE(machine, 0x84);
    return bytes;
  };
  const elf = (machine) => {
    const bytes = Buffer.alloc(64);
    bytes.writeUInt32BE(0x7f454c46, 0);
    bytes[4] = 2;
    bytes[5] = 1;
    bytes.writeUInt16LE(machine, 18);
    return bytes;
  };
  const macho = (cpu) => {
    const bytes = Buffer.alloc(32);
    bytes.writeUInt32LE(0xfeedfacf, 0);
    bytes.writeUInt32LE(cpu, 4);
    return bytes;
  };
  assert.equal(executableProblem(pe(0x8664), "windows-x64"), undefined);
  assert.equal(executableProblem(elf(62), "linux-x64"), undefined);
  assert.equal(executableProblem(macho(0x01000007), "macos-x64"), undefined);
  assert.equal(executableProblem(macho(0x0100000c), "macos-arm64"), undefined);
  assert.match(executableProblem(macho(0x0100000c), "macos-x64"), /应为 Mach-O x64.*实际为 Mach-O arm64/);
  assert.match(executableProblem(pe(0xaa64), "windows-x64"), /实际为 PE arm64/);
  assert.match(executableProblem(elf(62), "windows-x64"), /实际为 ELF x64/);
  assert.ok(executableProblem(randomBytes(256), "linux-x64"));
});

/** 读取 tar.gz：逐项核对 ustar 头的 magic 与校验和，并确认以两个全零块结尾。 */
function readTarGz(archive) {
  const tar = gunzipSync(archive);
  assert.equal(tar.length % 512, 0);
  const entries = [];
  let offset = 0;
  for (;;) {
    const header = tar.subarray(offset, offset + 512);
    offset += 512;
    if (header.every((byte) => byte === 0)) break;
    const field = (start, end) => header.toString("latin1", start, end).replace(/\0.*$/s, "").trim();
    let sum = 0;
    for (let i = 0; i < 512; i++) sum += i >= 148 && i < 156 ? 0x20 : header[i];
    assert.equal(parseInt(field(148, 156), 8), sum, "tar 头校验和");
    assert.equal(header.toString("latin1", 257, 265), "ustar\u000000");
    const size = parseInt(field(124, 136), 8);
    entries.push({
      name: header.toString("utf8", 0, 100).replace(/\0.*$/s, ""),
      type: field(156, 157),
      mode: parseInt(field(100, 108), 8),
      data: Buffer.from(tar.subarray(offset, offset + size)),
    });
    offset += Math.ceil(size / 512) * 512;
  }
  assert.equal(offset + 512, tar.length, "归档应以两个全零块结尾");
  assert.ok(tar.subarray(offset).every((byte) => byte === 0));
  return entries;
}

test("createTarGz 生成的归档可以逐项还原", () => {
  const sizes = [0, 1, 511, 512, 513, 1024];
  for (let round = 0; round < 50; round++) {
    const entries = [{ name: "bin/", type: "dir", mode: 0o755 }];
    for (const name of ["bin/prism-plugin-kiro", "LICENSE", "pluginbridge-plugin.yaml"]) {
      const size = round < sizes.length ? sizes[round] : randomInt(0, 4096);
      entries.push({ name, type: "file", mode: name.startsWith("bin/") ? 0o755 : 0o644, data: randomBytes(size) });
    }
    const restored = readTarGz(createTarGz(entries));
    assert.deepEqual(
      restored,
      entries.map(({ name, type, mode, data }) => ({ name, type: type === "dir" ? "5" : "0", mode, data: data ?? Buffer.alloc(0) })),
    );
  }
  assert.throws(() => createTarGz([{ name: "../escape", type: "file", mode: 0o644, data: Buffer.alloc(1) }]), /不合法/);
  assert.throws(() => createTarGz([{ name: "bin", type: "dir", mode: 0o755 }]), /必须以 \/ 结尾/);
});

test("inspectArtifacts 确认四个平台包齐全且与文件一致", async () => {
  const { info } = await inspectRelease(repoRoot);
  /** 写出四个平台包与 SDK 格式的 plugin-release.json，再按 edit 改动元数据或目录。 */
  const problemsAfter = async (edit = () => {}) => {
    const dir = await tempDir();
    const assets = [];
    for (const platform of PLATFORMS) {
      const filename = archiveName(info.version, platform);
      const bytes = randomBytes(1000 + randomInt(0, 1000));
      await writeFile(join(dir, filename), bytes);
      assets.push({ platform, filename, sha256: sha256(bytes), size_bytes: bytes.length });
    }
    const metadata = {
      schema_version: 1,
      plugin_id: info.id,
      version: info.version,
      display_name: info.displayName,
      description: info.description ?? "",
      icon_url: info.iconURL,
      icon_svg_url: info.iconSVGURL,
      plugin_protocol_version: info.protocolVersion,
      min_hub_version: info.minHubVersion,
      channel: "stable",
      supported_platforms: assets.map((asset) => asset.platform),
      assets,
    };
    await edit(metadata, dir);
    await writeFile(join(dir, RELEASE_METADATA_FILE), JSON.stringify(metadata, null, 2));
    return inspectArtifacts(dir, info);
  };

  const ok = await problemsAfter();
  assert.deepEqual(ok.problems, []);
  assert.deepEqual(ok.rows.map((row) => row.platform), PLATFORMS);

  const cases = [
    [(m) => { m.assets = m.assets.filter((a) => a.platform !== "macos-x64"); m.supported_platforms = m.assets.map((a) => a.platform); }, /缺少平台包：macos-x64/],
    [(m) => { m.supported_platforms.pop(); }, /supported_platforms/],
    [(m) => { m.assets[0].sha256 = "0".repeat(64); }, /sha256 与文件内容不符/],
    [(m) => { m.assets[1].size_bytes += 1; }, /size_bytes/],
    [(m) => { m.assets[2].filename = "kiro-latest.tar.gz"; }, /filename/],
    [(m) => { m.assets.push({ ...m.assets[0] }); }, /出现了不止一次/],
    [(m) => { m.version = "0.0.1"; }, /version/],
    [(_, dir) => writeFile(join(dir, "notes.txt"), "x"), /以外的条目：notes\.txt/],
    [(m, dir) => rm(join(dir, m.assets[3].filename)), /发布目录中没有/],
  ];
  for (const [edit, expected] of cases) {
    const { problems } = await problemsAfter(edit);
    assert.ok(problems.some((problem) => expected.test(problem)), `应报告 ${expected}，实际为 ${JSON.stringify(problems)}`);
  }
});
