package main

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// keyLines 返回以 key: 开头（忽略缩进）的前两行的行号。
func keyLines(text, key string) (int, int) {
	var lines []int
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), key+":") {
			lines = append(lines, i+1)
		}
	}
	if len(lines) < 2 {
		return 0, 0
	}
	return lines[0], lines[1]
}

// 覆盖：需求 2.5（YAML 中的重复键被拒：顶层与嵌套映射都检查，值相同也算重复，报告字段路径与两处行号）
func TestYAMLDuplicateKeys(t *testing.T) {
	data, err := os.ReadFile(repoManifest)
	if err != nil {
		t.Fatal(err)
	}
	base := string(data)
	nested := strings.Replace(base, "    reasoning: stable", "    model: interactive\n    reasoning: stable", 1)
	if nested == base {
		t.Fatal("Manifest 中找不到 runtime_controls.native.reasoning，无法构造嵌套的重复键")
	}
	cases := []struct{ name, text, path, key string }{
		{"顶层重复且值相同", base + "id: kiro\n", "$.id", "id"},
		{"嵌套映射中重复", nested, "$.runtime_controls.native.model", "model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, problems := decodeYAML([]byte(tc.text))
			first, second := keyLines(tc.text, tc.key)
			want := violation{path: tc.path, keyword: "yaml", message: fmt.Sprintf("第 %d 行：重复的键 %q，首次出现在第 %d 行", second, tc.key, first)}
			if len(problems) != 1 || problems[0] != want {
				t.Fatalf("应只报告 %v，实际：%v", want, problems)
			}
		})
	}
}

// 覆盖：需求 2.5（yaml.v3 读取规则：标量类型、别名展开、时间戳样式的值保持字符串；多个文档、空文件、语法错误、
// 引用自身的锚点、非标量的键与非有限数值被拒）
func TestDecodeYAML(t *testing.T) {
	got, problems := decodeYAML([]byte("base: &b {x: 1}\nuse: *b\nwhen: 2026-01-01\nquoted: \"1\"\nnum: 1.5\nflag: true\nnothing: ~\n"))
	want := map[string]any{
		"base": map[string]any{"x": 1.0}, "use": map[string]any{"x": 1.0},
		"when": "2026-01-01", "quoted": "1", "num": 1.5, "flag": true, "nothing": nil,
	}
	if len(problems) > 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("解析结果不符：got=%#v problems=%v", got, problems)
	}

	rejects := []struct{ name, text, path, fragment string }{
		{"多个文档", "a: 1\n---\nb: 2\n", "$", "多个 YAML 文档"},
		{"空文件", "", "$", "没有 YAML 文档"},
		{"语法错误", "a: [1, 2\n", "$", "YAML 解析失败"},
		{"锚点引用自身", "a: &x\n  b: *x\n", "$.a.b.b", "引用了包含它自身的锚点"},
		{"键不是标量", "? [a, b]\n: 1\n", "$", "键必须是标量"},
		{"非有限数值", "size: .inf\n", "$.size", "非有限数值"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			_, problems := decodeYAML([]byte(tc.text))
			if len(problems) != 1 || problems[0].path != tc.path || !strings.Contains(problems[0].message, tc.fragment) {
				t.Fatalf("应在 %s 报告“%s”，实际：%v", tc.path, tc.fragment, problems)
			}
		})
	}
}
