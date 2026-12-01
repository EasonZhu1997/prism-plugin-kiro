package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// repoManifest 是本插件 Manifest 相对本包目录的路径。
var repoManifest = filepath.Join("..", "..", "pluginbridge-plugin.yaml")

// sdkConformanceDir 只查询一次锁定版本 SDK 的 conformance 目录，并确认 SDK 位于 Go 模块缓存中，
// 而不是相邻目录的 checkout（例如 go.mod 误加了 replace）。
var sdkConformanceDir = sync.OnceValues(func() (string, error) {
	dir, err := lockedSDKDir()
	if err != nil {
		return "", err
	}
	out, err := goCommand("env", "GOMODCACHE").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMODCACHE 失败：%w", err)
	}
	cache := strings.TrimSpace(string(out))
	if rel, err := filepath.Rel(cache, dir); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("SDK 目录不在 Go 模块缓存 %s 中：%s", cache, dir)
	}
	return filepath.Join(dir, "conformance"), nil
})

func sdkConformance(t *testing.T) string {
	t.Helper()
	dir, err := sdkConformanceDir()
	if err != nil {
		t.Fatalf("定位锁定版本的 SDK 失败：%v", err)
	}
	return dir
}

// mustSchema 加载锁定版本 SDK 的 conformance 目录中的 schema。
func mustSchema(t *testing.T, name string) *schema {
	t.Helper()
	s, err := loadSchema(filepath.Join(sdkConformance(t), name))
	if err != nil {
		t.Fatalf("加载 SDK 的 %s 失败：%v", name, err)
	}
	return s
}

// readManifest 用与命令行相同的方式读取本插件的 Manifest。
func readManifest(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(repoManifest)
	if err != nil {
		t.Fatal(err)
	}
	v, problems := decodeYAML(data)
	if len(problems) > 0 {
		t.Fatalf("读取 pluginbridge-plugin.yaml 失败：%v", problems)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("pluginbridge-plugin.yaml 的顶层不是映射：%T", v)
	}
	return m
}

// hasProblem 判断是否有路径与关键字都匹配的问题。
func hasProblem(problems []violation, path, keyword string) bool {
	for _, p := range problems {
		if p.path == path && p.keyword == keyword {
			return true
		}
	}
	return false
}

// 覆盖：需求 2.5（用锁定版本 SDK 的 fixtures 自检校验器：manifest.valid.json 通过，
// manifest.invalid-unknown-field.json 只因未知字段 unexpected 被拒）
func TestSDKFixtures(t *testing.T) {
	s := mustSchema(t, "manifest.schema.json")
	dir := sdkConformance(t)

	problems, err := checkFile(s, filepath.Join(dir, "manifest.valid.json"))
	if err != nil || len(problems) > 0 {
		t.Fatalf("SDK 的 valid fixture 应通过：err=%v problems=%v", err, problems)
	}

	problems, err = checkFile(s, filepath.Join(dir, "manifest.invalid-unknown-field.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !hasProblem(problems, "$.unexpected", "additionalProperties") {
		t.Fatalf("SDK 的 invalid fixture 应只因未知字段 unexpected 被拒，实际：%v", problems)
	}
}

// 覆盖：需求 2.5（本插件的 pluginbridge-plugin.yaml 由 yaml.v3 直接读取，按 SDK 的 manifest.schema.json
// 严格通过、不设任何豁免；并满足官方校验的附加要求：schema_version 为 1、plugin_protocol_version 为 "4"、
// 同时声明 icon_url 与 icon_svg_url）
func TestPluginManifest(t *testing.T) {
	s := mustSchema(t, "manifest.schema.json")
	problems, err := checkFile(s, repoManifest)
	if err != nil || len(problems) > 0 {
		t.Fatalf("pluginbridge-plugin.yaml 应严格通过：err=%v problems=%v", err, problems)
	}

	m := readManifest(t)
	if m["schema_version"] != 1.0 || m["plugin_protocol_version"] != "4" {
		t.Errorf("schema_version 应为 1、plugin_protocol_version 应为 \"4\"，实际为 %v、%v", m["schema_version"], m["plugin_protocol_version"])
	}
	for _, field := range []string{"icon_url", "icon_svg_url"} {
		if v, _ := m[field].(string); strings.TrimSpace(v) == "" {
			t.Errorf("官方校验要求声明 %s", field)
		}
	}
}

// syntheticRelease 按 SDK create-release-metadata 的输出格式构造 plugin-release.json 的内容：字段取自本插件的
// Manifest，四个平台包按名称排序，SHA-256 与字节数由确定的伪归档内容计算。
func syntheticRelease(t *testing.T) map[string]any {
	t.Helper()
	m := readManifest(t)
	release := map[string]any{
		"schema_version": 1,
		"plugin_id":      m["id"],
		"version":        m["version"],
		"channel":        "stable",
	}
	for _, field := range []string{"display_name", "description", "icon_url", "icon_svg_url", "plugin_protocol_version", "min_hub_version"} {
		release[field] = m[field]
	}
	var platforms, assets []any
	for i, platform := range []string{"linux-x64", "macos-arm64", "macos-x64", "windows-x64"} {
		archive := bytes.Repeat([]byte("kiro-"+platform+"\n"), 100*(i+1))
		sum := sha256.Sum256(archive)
		platforms = append(platforms, platform)
		assets = append(assets, map[string]any{
			"platform":   platform,
			"filename":   fmt.Sprintf("%s-%s-%s.tar.gz", m["id"], m["version"], platform),
			"sha256":     hex.EncodeToString(sum[:]),
			"size_bytes": len(archive),
		})
	}
	release["supported_platforms"] = platforms
	release["assets"] = assets
	return release
}

// cloneJSON 深拷贝一个 JSON 对象。
func cloneJSON(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// writeJSON 把 v 写成临时目录中的 plugin-release.json 并返回路径。
func writeJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plugin-release.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 覆盖：需求 23.4（按 SDK 的 plugin-release.schema.json 构造含四个平台包 SHA-256 与字节数的 plugin-release.json：
// 合规时通过，字节数取下限 1 时通过；缺字段、字节数为负或为零、非整数、类型错误、摘要格式错误、平台不合法、
// 未声明的字段、空的 assets、重复的平台与图标地址中的 Unicode 空白被拒）
func TestPluginReleaseMetadata(t *testing.T) {
	s := mustSchema(t, "plugin-release.schema.json")
	valid := syntheticRelease(t)
	problems, err := checkFile(s, writeJSON(t, valid))
	if err != nil || len(problems) > 0 {
		t.Fatalf("合成的 plugin-release.json 应通过：err=%v problems=%v", err, problems)
	}

	asset := func(m map[string]any, i int) map[string]any { return m["assets"].([]any)[i].(map[string]any) }
	cases := []struct {
		name    string
		mutate  func(m map[string]any)
		path    string // 期望的问题路径；为空表示应当通过
		keyword string
	}{
		{"字节数为下限 1", func(m map[string]any) { asset(m, 0)["size_bytes"] = 1 }, "", ""},
		{"缺少 assets", func(m map[string]any) { delete(m, "assets") }, "$.assets", "required"},
		{"平台包缺少 sha256", func(m map[string]any) { delete(asset(m, 0), "sha256") }, "$.assets[0].sha256", "required"},
		{"字节数为负", func(m map[string]any) { asset(m, 1)["size_bytes"] = -1 }, "$.assets[1].size_bytes", "minimum"},
		{"字节数为零", func(m map[string]any) { asset(m, 1)["size_bytes"] = 0 }, "$.assets[1].size_bytes", "minimum"},
		{"字节数不是整数", func(m map[string]any) { asset(m, 2)["size_bytes"] = 1.5 }, "$.assets[2].size_bytes", "type"},
		{"字节数是字符串", func(m map[string]any) { asset(m, 2)["size_bytes"] = "1024" }, "$.assets[2].size_bytes", "type"},
		{"sha256 为大写", func(m map[string]any) {
			a := asset(m, 3)
			a["sha256"] = strings.ToUpper(a["sha256"].(string))
		}, "$.assets[3].sha256", "pattern"},
		{"平台不在枚举中", func(m map[string]any) { asset(m, 3)["platform"] = "windows-arm64" }, "$.assets[3].platform", "enum"},
		{"平台包含未声明的字段", func(m map[string]any) { asset(m, 0)["url"] = "https://example.com/kiro.tar.gz" }, "$.assets[0].url", "additionalProperties"},
		{"assets 为空", func(m map[string]any) { m["assets"] = []any{} }, "$.assets", "minItems"},
		{"supported_platforms 重复", func(m map[string]any) { m["supported_platforms"] = []any{"linux-x64", "linux-x64"} }, "$.supported_platforms", "uniqueItems"},
		{"schema_version 为字符串", func(m map[string]any) { m["schema_version"] = "1" }, "$.schema_version", "const"},
		{"图标地址含全角空格", func(m map[string]any) { m["icon_url"] = "https://registry.npmmirror.com/kiro\u3000logo.webp" }, "$.icon_url", "pattern"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := cloneJSON(t, valid)
			tc.mutate(m)
			problems, err := checkFile(s, writeJSON(t, m))
			switch {
			case err != nil:
				t.Fatal(err)
			case tc.path == "" && len(problems) > 0:
				t.Fatalf("应通过，实际：%v", problems)
			case tc.path != "" && !hasProblem(problems, tc.path, tc.keyword):
				t.Fatalf("应在 %s 报告 %s 问题，实际：%v", tc.path, tc.keyword, problems)
			}
		})
	}
}

// 覆盖：需求 2.5、23.4（命令行：通过时退出码为 0；不符合 schema 时退出码为 1，逐条输出中文原因与字段路径；
// 参数、文件或 schema 有问题时退出码为 2；省略 -schema 时使用锁定版本 SDK 的 manifest.schema.json；
// 输出中不含用户主目录，包括临时目录以 Windows 8.3 短路径给出时）
func TestRun(t *testing.T) {
	sdk := sdkConformance(t)
	manifestSchema := filepath.Join(sdk, "manifest.schema.json")
	releaseSchema := filepath.Join(sdk, "plugin-release.schema.json")
	tmp := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	manifestText, err := os.ReadFile(repoManifest)
	if err != nil {
		t.Fatal(err)
	}
	dupManifest := write("dup.yaml", string(manifestText)+"id: kiro\n")
	release := syntheticRelease(t)
	release["assets"].([]any)[0].(map[string]any)["size_bytes"] = -1
	badRelease := writeJSON(t, release)
	unsupported := write("unsupported.schema.json", `{"type": "object", "oneOf": [{"required": ["id"]}]}`)

	cases := []struct {
		name string
		args []string
		code int
		want []string
	}{
		{"Manifest 通过", []string{"-schema", manifestSchema, "-manifest", repoManifest}, exitOK, []string{"符合"}},
		{"默认使用锁定版本 SDK 的 manifest schema", []string{"-manifest", repoManifest}, exitOK, []string{"符合", "manifest.schema.json"}},
		{"未知字段", []string{"-schema", manifestSchema, "-manifest", filepath.Join(sdk, "manifest.invalid-unknown-field.json")}, exitInvalid,
			[]string{"不通过  $.unexpected：未知字段", "共 1 处问题"}},
		{"YAML 重复键", []string{"-manifest", dupManifest}, exitInvalid, []string{"不通过  $.id：", "重复的键"}},
		{"发布元数据字节数为负", []string{"-schema", releaseSchema, "-manifest", badRelease}, exitInvalid,
			[]string{"不通过  $.assets[0].size_bytes：数值 -1 小于最小值 1"}},
		{"缺少 -manifest", []string{"-schema", manifestSchema}, exitUsage, []string{"缺少 -manifest"}},
		{"多余的位置参数", []string{"-manifest", repoManifest, "extra"}, exitUsage, []string{"不接受位置参数"}},
		{"文件不存在", []string{"-schema", manifestSchema, "-manifest", filepath.Join(tmp, "missing.yaml")}, exitUsage, []string{"无法读取"}},
		{"schema 含未实现的关键字", []string{"-schema", unsupported, "-manifest", repoManifest}, exitUsage, []string{`不支持的关键字 "oneOf"`}},
	}
	leaks := displayTestLeaks()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(tc.args, &out); code != tc.code {
				t.Fatalf("退出码应为 %d，实际为 %d；输出：\n%s", tc.code, code, out.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("输出应包含 %q，实际：\n%s", w, out.String())
				}
			}
			if displayTestLeaked(out.String(), leaks) {
				t.Errorf("输出不应包含用户主目录（包括 Windows 的 8.3 短路径写法），实际：\n%s", out.String())
			}
		})
	}
}
