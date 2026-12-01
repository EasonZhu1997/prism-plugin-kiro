package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// draft202012 是本解释器支持的唯一 JSON Schema 草案；SDK 的 manifest 与 plugin-release schema 都声明了它。
const draft202012 = "https://json-schema.org/draft/2020-12/schema"

// validationKeywords 是本解释器实现的关键字。schema 中出现其他关键字（注解关键字除外）时一律报错。
var validationKeywords = []string{
	"$ref", "$defs", "type", "const", "enum", "pattern", "minLength", "maxLength", "minimum",
	"properties", "required", "additionalProperties", "items", "minItems", "uniqueItems",
}

// jsonTypes 是 type 关键字可用的类型名。
var jsonTypes = map[string]bool{
	"null": true, "boolean": true, "object": true, "array": true, "number": true, "string": true, "integer": true,
}

// violation 是一处校验问题。path 是问题在待校验文件中的位置，形如 $.assets[0].size_bytes；
// keyword 是触发问题的 schema 关键字，文件本身无法解析或含重复键时为 yaml 或 json。
type violation struct {
	path    string
	keyword string
	message string
}

// schema 是检查过的 schema 文档：只含受支持的关键字，每个 pattern 都已编译，每个 $ref 都能解析。
type schema struct {
	root     any
	refs     map[string]any
	patterns map[string]*regexp.Regexp
}

// loadSchema 读取并检查 schema 文件。
func loadSchema(path string) (*schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取：%w", pathError(err))
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("不是合法的 JSON：%w", err)
	}
	return compileSchema(doc)
}

// compileSchema 检查整个 schema 文档，预先编译 pattern 并解析 $ref。文档里只要有本解释器没有实现的
// 关键字就报错：宁可拒绝运行，也不把没有执行的约束当作“通过”。
func compileSchema(doc any) (*schema, error) {
	c := &compiler{
		s:       &schema{root: doc, refs: map[string]any{}, patterns: map[string]*regexp.Regexp{}},
		visited: map[string]bool{},
	}
	c.check(doc, "#")
	if len(c.errs) > 0 {
		return nil, errors.Join(c.errs...)
	}
	return c.s, nil
}

// compiler 遍历 schema 文档。位置用 URI 片段形式的 JSON Pointer 表示（# 为根），与 $ref 的写法一致。
type compiler struct {
	s       *schema
	visited map[string]bool
	errs    []error
}

func (c *compiler) failf(loc, format string, args ...any) {
	c.errs = append(c.errs, fmt.Errorf("%s：%s", loc, fmt.Sprintf(format, args...)))
}

// check 检查位于 loc 的子 schema，同一位置只检查一次。
func (c *compiler) check(node any, loc string) {
	if c.visited[loc] {
		return
	}
	c.visited[loc] = true
	obj, ok := node.(map[string]any)
	if !ok {
		if _, isBool := node.(bool); !isBool {
			c.failf(loc, "schema 必须是对象或布尔值")
		}
		return
	}
	for _, kw := range slices.Sorted(maps.Keys(obj)) {
		val := obj[kw]
		at := loc + "/" + escapeToken(kw)
		switch kw {
		case "$schema":
			if val != draft202012 {
				c.failf(at, "只支持 JSON Schema draft 2020-12（%s），实际为 %s", draft202012, render(val))
			}
		case "$id", "$comment", "title", "description":
			if _, ok := val.(string); !ok {
				c.failf(at, "取值必须是字符串")
			}
		case "default", "examples", "deprecated", "readOnly", "writeOnly":
			// 注解关键字，不影响校验结果。
		case "$defs", "properties":
			subs, ok := val.(map[string]any)
			if !ok {
				c.failf(at, "取值必须是对象")
				continue
			}
			for _, name := range slices.Sorted(maps.Keys(subs)) {
				c.check(subs[name], at+"/"+escapeToken(name))
			}
		case "additionalProperties", "items":
			c.check(val, at)
		case "$ref":
			c.checkRef(val, at)
		case "type":
			c.checkType(val, at)
		case "const":
			// 任意 JSON 值都可以作为 const。
		case "enum":
			if _, ok := val.([]any); !ok {
				c.failf(at, "取值必须是数组")
			}
		case "pattern":
			c.checkPattern(val, at)
		case "minLength", "maxLength", "minItems":
			if f, ok := val.(float64); !ok || f < 0 || !isInteger(f) {
				c.failf(at, "取值必须是非负整数")
			}
		case "minimum":
			if _, ok := val.(float64); !ok {
				c.failf(at, "取值必须是数值")
			}
		case "required":
			if !isStringArray(val) {
				c.failf(at, "取值必须是字符串数组")
			}
		case "uniqueItems":
			if _, ok := val.(bool); !ok {
				c.failf(at, "取值必须是布尔值")
			}
		default:
			c.failf(at, "不支持的关键字 %q：本校验器只实现 %s，需先补充实现再校验", kw, strings.Join(validationKeywords, "、"))
		}
	}
}

// checkRef 解析 $ref 并检查其目标：目标不在 $defs 等常规位置时同样要检查。只由 $ref 串成的环
// 会让校验无限递归，因此报错。
func (c *compiler) checkRef(val any, at string) {
	ref, ok := val.(string)
	if !ok {
		c.failf(at, "取值必须是字符串")
		return
	}
	target, err := resolvePointer(c.s.root, ref)
	if err != nil {
		c.failf(at, "%v", err)
		return
	}
	if loop := refLoop(c.s.root, ref); loop != "" {
		c.failf(at, "$ref 形成循环：%s", loop)
		return
	}
	c.s.refs[ref] = target
	c.check(target, ref)
}

// refLoop 沿“目标本身又是 $ref”的链条前进；回到链上已有的引用时返回这条链，否则返回空串。
func refLoop(root any, ref string) string {
	chain := []string{ref}
	for {
		target, err := resolvePointer(root, ref)
		if err != nil {
			return ""
		}
		obj, ok := target.(map[string]any)
		if !ok {
			return ""
		}
		next, ok := obj["$ref"].(string)
		if !ok {
			return ""
		}
		seen := slices.Contains(chain, next)
		chain = append(chain, next)
		if seen {
			return strings.Join(chain, " → ")
		}
		ref = next
	}
}

func (c *compiler) checkType(val any, at string) {
	names, ok := val.([]any)
	if !ok {
		names = []any{val}
	}
	if len(names) == 0 {
		c.failf(at, "类型列表不能为空")
	}
	for _, n := range names {
		if s, ok := n.(string); !ok || !jsonTypes[s] {
			c.failf(at, "未知的类型 %s", render(n))
		}
	}
}

func (c *compiler) checkPattern(val any, at string) {
	p, ok := val.(string)
	if !ok {
		c.failf(at, "取值必须是字符串")
		return
	}
	if _, done := c.s.patterns[p]; done {
		return
	}
	re, err := compileECMAPattern(p)
	if err != nil {
		c.failf(at, "正则 %q 无法使用：%v", p, err)
		return
	}
	c.s.patterns[p] = re
}

// ecmaSpace 是 ECMAScript 正则中 \s 匹配的字符，写成 Go 正则方括号内的形式：ASCII 空白与 \v、
// U+FEFF，以及 Unicode 的空格分隔符（Zs）、行分隔符与段分隔符。
const ecmaSpace = `\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}`

// ecmaDot 是 ECMAScript 中 . 匹配的字符：行终止符（\n、\r、U+2028、U+2029）以外的任意字符。
const ecmaDot = `[^\n\r\x{2028}\x{2029}]`

// compileECMAPattern 编译 JSON Schema 的 pattern。pattern 按 ECMA-262 解释（SDK 官方校验器 Ajv 以 u 标志
// 编译），而 Go 的 RE2 有两处会悄悄改变结果的字符集差异：\s 只匹配 ASCII 空白（且不含 \v），. 会匹配 \r、
// U+2028 与 U+2029。这里先把 \s、\S 与方括号外的 . 换成 ECMAScript 的字符集再编译；RE2 不支持的写法
// （例如环视与反向引用）编译失败，由调用方作为 schema 错误报告。
func compileECMAPattern(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(p); i++ {
		ch := p[i]
		switch {
		case ch == '\\' && i+1 < len(p):
			i++
			switch esc := p[i]; {
			case esc == 's' && inClass:
				b.WriteString(ecmaSpace)
			case esc == 's':
				b.WriteString("[" + ecmaSpace + "]")
			case esc == 'S' && inClass:
				return nil, errors.New(`不支持方括号内的 \S`)
			case esc == 'S':
				b.WriteString("[^" + ecmaSpace + "]")
			default:
				b.WriteByte('\\')
				b.WriteByte(esc)
			}
		case ch == '.' && !inClass:
			b.WriteString(ecmaDot)
		default:
			if ch == '[' && !inClass {
				inClass = true
			} else if ch == ']' && inClass {
				inClass = false
			}
			b.WriteByte(ch)
		}
	}
	return regexp.Compile(b.String())
}

// validate 按 schema 校验 JSON 数据模型中的值（对象为 map[string]any，数组为 []any，数值为 float64），
// 返回全部问题。
func (s *schema) validate(instance any) []violation {
	v := &validation{s: s}
	v.check(instance, s.root, "$")
	return v.out
}

type validation struct {
	s   *schema
	out []violation
}

func (v *validation) reportf(path, keyword, format string, args ...any) {
	v.out = append(v.out, violation{path: path, keyword: keyword, message: fmt.Sprintf(format, args...)})
}

// check 按子 schema sch 校验 node。类型、const 或 enum 不符时不再检查其余关键字，避免连带报出无意义的问题。
func (v *validation) check(node, sch any, path string) {
	obj, ok := sch.(map[string]any)
	if !ok {
		if allowed, isBool := sch.(bool); isBool && !allowed {
			v.reportf(path, "false", "schema 不允许此处出现任何值")
		}
		return
	}
	if ref, ok := obj["$ref"].(string); ok {
		v.check(node, v.s.refs[ref], path)
	}
	if t, ok := obj["type"]; ok && !typeMatches(node, t) {
		v.reportf(path, "type", "类型应为 %s，实际为 %s", typeList(t), describe(node))
		return
	}
	if want, ok := obj["const"]; ok && !jsonEqual(node, want) {
		v.reportf(path, "const", "取值必须为 %s，实际为 %s", render(want), render(node))
		return
	}
	if options, ok := obj["enum"].([]any); ok && !slices.ContainsFunc(options, func(o any) bool { return jsonEqual(node, o) }) {
		v.reportf(path, "enum", "取值必须是 %s 之一，实际为 %s", render(options), render(node))
		return
	}
	switch n := node.(type) {
	case string:
		v.checkString(n, obj, path)
	case float64:
		if lower, ok := obj["minimum"].(float64); ok && n < lower {
			v.reportf(path, "minimum", "数值 %s 小于最小值 %s", render(n), render(lower))
		}
	case map[string]any:
		v.checkObject(n, obj, path)
	case []any:
		v.checkArray(n, obj, path)
	}
}

// checkString 检查长度与 pattern。长度按 Unicode 码点计数，与 JSON Schema 的规定一致。
func (v *validation) checkString(s string, sch map[string]any, path string) {
	n := utf8.RuneCountInString(s)
	if lower, ok := sch["minLength"].(float64); ok && float64(n) < lower {
		v.reportf(path, "minLength", "字符串长度 %d 小于最小长度 %s", n, render(lower))
	}
	if upper, ok := sch["maxLength"].(float64); ok && float64(n) > upper {
		v.reportf(path, "maxLength", "字符串长度 %d 超过最大长度 %s", n, render(upper))
	}
	if p, ok := sch["pattern"].(string); ok && !v.s.patterns[p].MatchString(s) {
		v.reportf(path, "pattern", "字符串 %s 不匹配正则 %s", render(s), p)
	}
}

func (v *validation) checkObject(o, sch map[string]any, path string) {
	if required, ok := sch["required"].([]any); ok {
		for _, r := range required {
			name, _ := r.(string)
			if _, present := o[name]; !present {
				v.reportf(childPath(path, name), "required", "缺少必填字段")
			}
		}
	}
	props, _ := sch["properties"].(map[string]any)
	extra, hasExtra := sch["additionalProperties"]
	for _, key := range slices.Sorted(maps.Keys(o)) {
		at := childPath(path, key)
		if sub, declared := props[key]; declared {
			v.check(o[key], sub, at)
			continue
		}
		if !hasExtra {
			continue
		}
		if allowed, isBool := extra.(bool); isBool && !allowed {
			v.reportf(at, "additionalProperties", "未知字段：schema 不允许出现未声明的字段")
			continue
		}
		v.check(o[key], extra, at)
	}
}

func (v *validation) checkArray(a []any, sch map[string]any, path string) {
	if lower, ok := sch["minItems"].(float64); ok && float64(len(a)) < lower {
		v.reportf(path, "minItems", "数组有 %d 项，少于最少的 %s 项", len(a), render(lower))
	}
	if unique, _ := sch["uniqueItems"].(bool); unique {
		if i, j, dup := firstDuplicate(a); dup {
			v.reportf(path, "uniqueItems", "数组元素 [%d] 与 [%d] 重复：%s", i, j, render(a[i]))
		}
	}
	if items, ok := sch["items"]; ok {
		for i, item := range a {
			v.check(item, items, indexPath(path, i))
		}
	}
}

func firstDuplicate(a []any) (int, int, bool) {
	for i := range a {
		for j := i + 1; j < len(a); j++ {
			if jsonEqual(a[i], a[j]) {
				return i, j, true
			}
		}
	}
	return 0, 0, false
}

// jsonTypeOf 返回值的 JSON Schema 类型名；小数部分为零的数值归为 integer。
func jsonTypeOf(v any) string {
	switch n := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64:
		if isInteger(n) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// isInteger 判断数值是否为整数。按 JSON Schema 的规定，1.0 这样小数部分为零的数也是整数。
func isInteger(f float64) bool {
	return !math.IsInf(f, 0) && f == math.Trunc(f)
}

// typeMatches 判断值是否属于 type 给出的类型（类型名或类型名数组）；integer 也属于 number。
func typeMatches(v, t any) bool {
	names, ok := t.([]any)
	if !ok {
		names = []any{t}
	}
	got := jsonTypeOf(v)
	for _, n := range names {
		if n == got || (n == "number" && got == "integer") {
			return true
		}
	}
	return false
}

func typeList(t any) string {
	names, ok := t.([]any)
	if !ok {
		return fmt.Sprint(t)
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, " 或 ")
}

// describe 给出值的 JSON 类型；标量另附取值，便于定位。
func describe(v any) string {
	switch v.(type) {
	case nil, map[string]any, []any:
		return jsonTypeOf(v)
	}
	return jsonTypeOf(v) + " " + render(v)
}

// jsonEqual 按 JSON Schema 的相等规则比较两个值：数值按数学值比较，对象与键的顺序无关，数组逐项比较。
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, jsonEqual)
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, jsonEqual)
	}
	return false
}

func isStringArray(v any) bool {
	items, ok := v.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

// render 把值写成单行文本供错误信息引用：字符串用带引号的 Go 写法（不可见字符会被转义），其他值用 JSON；
// 过长时截断。
func render(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(truncateRunes(s, 80))
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return truncateRunes(strings.TrimSuffix(b.String(), "\n"), 160)
}

func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

// childPath 返回对象字段的路径：由字母、数字、_ 与 - 组成的字段名写作 .name，其他写作 ["name"]。
func childPath(parent, key string) string {
	if isPlainKey(key) {
		return parent + "." + key
	}
	return parent + "[" + strconv.Quote(key) + "]"
}

func indexPath(parent string, i int) string {
	return parent + "[" + strconv.Itoa(i) + "]"
}

func isPlainKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		switch {
		case r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
		case i > 0 && (r == '-' || r >= '0' && r <= '9'):
		default:
			return false
		}
	}
	return true
}

// escapeToken 按 JSON Pointer 的规则转义一段路径：~ 写作 ~0，/ 写作 ~1。
func escapeToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// resolvePointer 解析文档内的 $ref（# 或以 #/ 开头的 JSON Pointer）。
func resolvePointer(root any, ref string) (any, error) {
	if ref == "#" {
		return root, nil
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("只支持文档内的 $ref（# 或以 #/ 开头），实际为 %q", ref)
	}
	cur := root
	for _, tok := range strings.Split(ref[2:], "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[tok]
			if !ok {
				return nil, fmt.Errorf("$ref %q 指向的位置不存在", ref)
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(node) {
				return nil, fmt.Errorf("$ref %q 指向的位置不存在", ref)
			}
			cur = node[i]
		default:
			return nil, fmt.Errorf("$ref %q 指向的位置不存在", ref)
		}
	}
	return cur, nil
}
