package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// redactor 把 runner 输出中的用户主目录替换为 ~（主目录路径属于隐私数据，不应出现在控制台与 CI 日志中）。覆盖主目录的
// 原样与正斜杠写法，Windows 上另含 8.3 短路径（%TEMP% 常以它出现）；替换不区分大小写。
type redactor struct {
	olds []string // 按长度从长到短排列
}

func newRedactor() *redactor {
	r := &redactor{}
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		return r
	}
	for _, h := range []string{home, shortPath(home)} {
		for _, v := range []string{h, filepath.ToSlash(h)} {
			if len(v) >= 3 && !slices.Contains(r.olds, v) {
				r.olds = append(r.olds, v)
			}
		}
	}
	// 先替换较长的写法，避免较短的写法截断它。
	slices.SortFunc(r.olds, func(a, b string) int { return len(b) - len(a) })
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
