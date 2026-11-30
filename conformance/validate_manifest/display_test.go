package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// displayTestLeaks 返回用户主目录在输出中可能出现的写法：原样与正斜杠写法，Windows 上另含 8.3 短路径。
// 没有可用的主目录时返回 nil。
func displayTestLeaks() []string {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		return nil
	}
	leaks := []string{home, filepath.ToSlash(home)}
	if short := shortPath(home); short != "" && !strings.EqualFold(short, home) {
		leaks = append(leaks, short, filepath.ToSlash(short))
	}
	return leaks
}

// displayTestLeaked 不区分大小写地报告 s 是否含主目录的任一写法。
func displayTestLeaked(s string, leaks []string) bool {
	lower := strings.ToLower(s)
	for _, leak := range leaks {
		if strings.Contains(lower, strings.ToLower(leak)) {
			return true
		}
	}
	return false
}

// displayTestCase 是 displayPath 的一组输入与期望输出。
type displayTestCase struct{ name, in, want string }

// 覆盖：需求 2.5、23.4（校验器输出的路径把用户主目录写作 ~：主目录原样的写法，Windows 上大小写不同、正斜杠与 8.3
// 短路径的写法都被替换——系统临时目录常以短路径给出；只是前缀相同的其他目录与相对路径保持不变；位于系统临时目录的
// 文件显示时不带出主目录的任何写法）
func TestDisplayPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		t.Skip("没有可用的用户主目录")
	}
	sep := string(filepath.Separator)
	cases := []displayTestCase{
		{"主目录本身", home, "~"},
		{"主目录下的文件", filepath.Join(home, "go", "pkg", "mod", "x.json"), "~" + sep + filepath.Join("go", "pkg", "mod", "x.json")},
		{"只是前缀相同的其他目录", home + "2" + sep + "x.yaml", home + "2" + sep + "x.yaml"},
		{"相对路径", "pluginbridge-plugin.yaml", "pluginbridge-plugin.yaml"},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases,
			displayTestCase{"大小写不同", strings.ToUpper(home) + `\x.yaml`, `~\x.yaml`},
			displayTestCase{"正斜杠写法", filepath.ToSlash(home) + "/x.yaml", "~/x.yaml"},
		)
		if short := shortPath(home); short != "" && !strings.EqualFold(short, home) {
			cases = append(cases,
				displayTestCase{"8.3 短路径", short + `\AppData\Local\Temp\x.yaml`, `~\AppData\Local\Temp\x.yaml`},
				displayTestCase{"8.3 短路径的小写写法", strings.ToLower(short) + `\x.yaml`, `~\x.yaml`},
			)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := displayPath(tc.in); got != tc.want {
				t.Errorf("displayPath 的结果为 %q，应为 %q", got, tc.want)
			}
		})
	}

	t.Run("系统临时目录中的文件", func(t *testing.T) {
		if got := displayPath(filepath.Join(t.TempDir(), "missing.yaml")); displayTestLeaked(got, displayTestLeaks()) {
			t.Errorf("显示的路径不应带出用户主目录：%q", got)
		}
	})
}
