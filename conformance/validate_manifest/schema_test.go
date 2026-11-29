package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// 覆盖：需求 2.5、23.4（schema 含未实现的关键字、取值不合法的关键字、无法解析或成环的 $ref、其他草案或
// RE2 无法编译的 pattern 时报错，不会把没有执行的约束当作通过）
func TestCompileSchemaRejectsUnsupported(t *testing.T) {
	cases := []struct{ name, schema, fragment string }{
		{"顶层未实现的关键字", `{"type": "object", "oneOf": []}`, `#/oneOf：不支持的关键字 "oneOf"`},
		{"嵌套未实现的关键字", `{"properties": {"assets": {"maxItems": 4}}}`, `#/properties/assets/maxItems：不支持的关键字 "maxItems"`},
		{"关键字取值不合法", `{"minimum": "1"}`, `#/minimum：取值必须是数值`},
		{"items 为数组", `{"items": [{"type": "string"}]}`, `#/items：schema 必须是对象或布尔值`},
		{"$ref 目标不存在", `{"$ref": "#/$defs/missing"}`, `指向的位置不存在`},
		{"$ref 指向外部文档", `{"$ref": "other.json#/a"}`, `只支持文档内的 $ref`},
		{"$ref 成环", `{"$defs": {"a": {"$ref": "#/$defs/b"}, "b": {"$ref": "#/$defs/a"}}, "$ref": "#/$defs/a"}`, `$ref 形成循环`},
		{"其他草案", `{"$schema": "http://json-schema.org/draft-07/schema#"}`, `只支持 JSON Schema draft 2020-12`},
		{"RE2 无法编译的 pattern", `{"pattern": "^(?=a)"}`, `无法使用`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc any
			if err := json.Unmarshal([]byte(tc.schema), &doc); err != nil {
				t.Fatal(err)
			}
			_, err := compileSchema(doc)
			if err == nil || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("应报告“%s”，实际：%v", tc.fragment, err)
			}
		})
	}
}

// 覆盖：需求 2.5、23.4（pattern 中的 \s、\S 与 . 按 ECMA-262 的字符集执行，与 SDK 官方校验器一致；
// 转义的反斜杠与方括号内的 . 保持原义）
func TestECMAPattern(t *testing.T) {
	cases := []struct {
		pattern, input string
		match          bool
	}{
		{`^\s$`, "\u3000", true},
		{`^\s$`, "\v", true},
		{`^[^\s/]+$`, "a\u00a0b", false},
		{`^\S+$`, "a\u2028b", false},
		{`^\S+$`, "kiro", true},
		{`^.$`, "\r", false},
		{`^.$`, "\u2029", false},
		{`^.$`, "中", true},
		{`^[.]$`, "a", false},
		{`^\\s$`, `\s`, true},
	}
	for _, tc := range cases {
		re, err := compileECMAPattern(tc.pattern)
		if err != nil {
			t.Fatalf("%s：%v", tc.pattern, err)
		}
		if got := re.MatchString(tc.input); got != tc.match {
			t.Errorf("%s 匹配 %q 应为 %v，实际为 %v", tc.pattern, tc.input, tc.match, got)
		}
	}
	if _, err := compileECMAPattern(`[\S]`); err == nil {
		t.Error(`方括号内的 \S 无法转换，应报错`)
	}
}
