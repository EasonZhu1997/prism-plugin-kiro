package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"
)

// obj 是线上 JSON 对象的通用表示。驱动按 SDK 的 snake_case 线协议直接读写这些对象，不依赖插件内部的类型。
type obj = map[string]any

func asObj(v any) obj {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// decodeObj 把载荷解析为 JSON 对象。
func decodeObj(raw json.RawMessage) (obj, error) {
	var m obj
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("载荷不是 JSON 对象：%s", clip(string(raw), 300))
	}
	return m, nil
}

// decodeList 把载荷解析为 JSON 数组。
func decodeList(raw json.RawMessage) ([]any, error) {
	var l []any
	if err := json.Unmarshal(raw, &l); err != nil || l == nil {
		return nil, fmt.Errorf("载荷不是 JSON 数组：%s", clip(string(raw), 300))
	}
	return l, nil
}

// nonEmpty 报告 v 是否为非空的字符串、数组或对象（与 real_smoke.py 的 nonempty 一致）。
func nonEmpty(v any) bool {
	switch t := v.(type) {
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return false
}

// optKey 返回控件取值或选项的标识：优先 target.option_id，其次 id、key、value、display_name、label
// （与 real_smoke.py 的 opt_key 一致）。
func optKey(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	m := asObj(v)
	if m == nil {
		return ""
	}
	if id := strings.TrimSpace(str(asObj(m["target"])["option_id"])); id != "" {
		return id
	}
	for _, k := range []string{"id", "key", "value", "display_name", "label"} {
		if s := strings.TrimSpace(str(m[k])); s != "" {
			return s
		}
	}
	return ""
}

// optTarget 返回切换动作的 target：选项自带的 target，没有时用 {"option_id": 选项标识}
// （与 real_smoke.py 的 opt_target 一致）。
func optTarget(v any) obj {
	if id := strings.TrimSpace(str(asObj(asObj(v)["target"])["option_id"])); id != "" {
		return obj{"option_id": id}
	}
	return obj{"option_id": optKey(v)}
}

// optionKeys 返回选项列表中各项的标识。
func optionKeys(v any) []string {
	var keys []string
	for _, item := range asList(v) {
		if k := optKey(item); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// findOption 返回选项列表中标识为 key 的一项。
func findOption(v any, key string) obj {
	for _, item := range asList(v) {
		if optKey(item) == key {
			return asObj(item)
		}
	}
	return nil
}

// actionIDs 返回详情或草稿控件 actions 中的动作 ID（小写）。
func actionIDs(snapshot obj) map[string]bool {
	ids := map[string]bool{}
	for _, a := range asList(snapshot["actions"]) {
		if id := strings.ToLower(strings.TrimSpace(str(asObj(a)["id"]))); id != "" {
			ids[id] = true
		}
	}
	return ids
}

// planAction 返回 plan_mode 中可用的 plan.set 动作的 target（{"enabled": bool}），与 real_smoke.py 的 plan_action 一致。
func planAction(snapshot obj) (obj, bool) {
	plan := asObj(snapshot["plan_mode"])
	if plan == nil {
		return nil, false
	}
	for _, a := range asList(plan["actions"]) {
		action := asObj(a)
		if strings.ToLower(strings.TrimSpace(str(action["id"]))) != "plan.set" || action["available"] == false {
			continue
		}
		if enabled, ok := asObj(action["target"])["enabled"].(bool); ok {
			return obj{"enabled": enabled}, true
		}
	}
	return nil, false
}

// planEnabled 返回 plan_mode.enabled 是否为 true。
func planEnabled(snapshot obj) bool {
	return asObj(snapshot["plan_mode"])["enabled"] == true
}

// hasHan 报告 s 是否含汉字（用于确认中文说明）。
func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// samePath 比较两个本地路径：清理分隔符，Windows 上不区分大小写。
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// clip 把文本压成单行并截断，用于失败说明。
func clip(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

// jsonText 返回 v 的紧凑 JSON 文本，用于失败说明。
func jsonText(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(data)
}

// snakeWireKey 与 SDK wire_case.go 的同名函数规则相同：PluginBridge v4 的线上键必须满足 key == snakeWireKey(key)。
func snakeWireKey(key string) string {
	var out strings.Builder
	runes := []rune(key)
	for i, c := range runes {
		if unicode.IsUpper(c) && i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			out.WriteByte('_')
		}
		out.WriteRune(unicode.ToLower(c))
	}
	return out.String()
}

// firstNonSnakeKey 返回 v 中第一个不是 snake_case 的对象键（按遍历顺序），没有时返回空串。
func firstNonSnakeKey(v any) string {
	switch t := v.(type) {
	case map[string]any:
		for k, item := range t {
			if k != snakeWireKey(k) {
				return k
			}
			if bad := firstNonSnakeKey(item); bad != "" {
				return bad
			}
		}
	case []any:
		for _, item := range t {
			if bad := firstNonSnakeKey(item); bad != "" {
				return bad
			}
		}
	}
	return ""
}

// checker 收集一个步骤中不符合要求的检查项；同一步骤的全部失败一起报告，相同的说明只记一次。
type checker struct {
	fails []string
}

// check 在 ok 为 false 时记下一条失败说明，并返回 ok。
func (c *checker) check(ok bool, format string, args ...any) bool {
	if !ok {
		c.fail(format, args...)
	}
	return ok
}

// fail 记下一条失败说明。
func (c *checker) fail(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	for _, f := range c.fails {
		if f == msg {
			return
		}
	}
	c.fails = append(c.fails, msg)
}

func (c *checker) failed() bool { return len(c.fails) > 0 }

// redactor 把驱动输出中的用户主目录替换为 ~（主目录路径属于隐私数据，不应出现在控制台与 CI 日志中）。
// 覆盖主目录的原样、正斜杠与 JSON 转义写法，Windows 上另含 8.3 短路径（%TEMP% 常以它出现）。
type redactor struct {
	olds []string // 按长度从长到短排列
}

func newRedactor() *redactor {
	r := &redactor{}
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		return r
	}
	variants := map[string]bool{}
	for _, h := range []string{home, shortPath(home)} {
		if len(h) < 3 {
			continue
		}
		variants[h], variants[filepath.ToSlash(h)], variants[strings.ReplaceAll(h, `\`, `\\`)] = true, true, true
	}
	for v := range variants {
		r.olds = append(r.olds, v)
	}
	// 先替换较长的写法，避免较短的写法截断它（例如 JSON 转义后的反斜杠）。
	sort.Slice(r.olds, func(i, j int) bool { return len(r.olds[i]) > len(r.olds[j]) })
	return r
}

func (r *redactor) apply(s string) string {
	for _, old := range r.olds {
		s = replaceFold(s, old, "~")
	}
	return s
}

// replaceFold 不区分大小写地替换（Windows 路径的盘符与目录名大小写可能不同）。
func replaceFold(s, old, repl string) string {
	if old == "" {
		return s
	}
	lower, lowerOld := strings.ToLower(s), strings.ToLower(old)
	if len(lower) != len(s) || len(lowerOld) != len(old) {
		return strings.ReplaceAll(s, old, repl)
	}
	var b strings.Builder
	for {
		i := strings.Index(lower, lowerOld)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(repl)
		s, lower = s[i+len(old):], lower[i+len(old):]
	}
}
