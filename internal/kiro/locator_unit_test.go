package kiro

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// Locator 的平台、环境变量与文件状态全部注入：测试不读取本机的环境变量、PATH 与 %LOCALAPPDATA%。
// 家目录、用户名与路径都是合成值，用户名统一为 alice，用来检查说明与日志不含用户目录。

const (
	locatorTestExec  fs.FileMode = 0o755
	locatorTestPlain fs.FileMode = 0o644
	locatorTestDir   fs.FileMode = fs.ModeDir | 0o755
)

// locatorTestHomes 是各平台的合成家目录。
var locatorTestHomes = map[string]string{
	"windows": `C:\Users\alice`,
	"darwin":  "/Users/alice",
	"linux":   "/home/alice",
}

// locatorTestFS 是注入 Locator 的内存文件系统，键为完整路径；Windows 路径不区分大小写，与 NTFS 一致。
type locatorTestFS struct {
	windows bool
	files   map[string]fs.FileMode
	stats   int // Stat 的调用次数
}

func (f *locatorTestFS) key(p string) string {
	if f.windows {
		return strings.ToLower(p)
	}
	return p
}

func (f *locatorTestFS) add(p string, mode fs.FileMode) { f.files[f.key(p)] = mode }

func (f *locatorTestFS) remove(p string) { delete(f.files, f.key(p)) }

func (f *locatorTestFS) stat(p string) (fs.FileInfo, error) {
	f.stats++
	mode, ok := f.files[f.key(p)]
	if !ok {
		return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
	}
	return locatorTestFileInfo{name: p, mode: mode}, nil
}

type locatorTestFileInfo struct {
	name string
	mode fs.FileMode
}

func (i locatorTestFileInfo) Name() string       { return i.name }
func (i locatorTestFileInfo) Size() int64        { return 0 }
func (i locatorTestFileInfo) Mode() fs.FileMode  { return i.mode }
func (i locatorTestFileInfo) ModTime() time.Time { return time.Time{} }
func (i locatorTestFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i locatorTestFileInfo) Sys() any           { return nil }

// locatorTestRig 是注入了合成平台、环境变量与内存文件系统的 Locator，日志写入 log。
type locatorTestRig struct {
	loc *Locator
	env map[string]string
	fs  *locatorTestFS
	log *bytes.Buffer
}

func newLocatorTestRig(goos string, env map[string]string) *locatorTestRig {
	if env == nil {
		env = map[string]string{}
	}
	r := &locatorTestRig{
		env: env,
		fs:  &locatorTestFS{windows: goos == "windows", files: map[string]fs.FileMode{}},
		log: &bytes.Buffer{},
	}
	red := redact.New(locatorTestHomes[goos])
	r.loc = NewLocator(LocatorConfig{
		GOOS:     goos,
		Getenv:   func(k string) string { return r.env[k] },
		Stat:     r.fs.stat,
		Redactor: red,
		Logger:   redact.NewLogger(r.log, red),
	})
	return r
}

// installElsewhere 在 PATH 与默认位置各放一个可用的 kiro-cli，用来确认覆盖变量无效时不会改用它们。
func (r *locatorTestRig) installElsewhere(goos string) {
	if goos == "windows" {
		r.env["PATH"] = `C:\tools`
		r.env["LOCALAPPDATA"] = `C:\Users\alice\AppData\Local`
		r.fs.add(`C:\tools\kiro-cli.exe`, locatorTestPlain)
		r.fs.add(`C:\Users\alice\AppData\Local\Kiro-Cli\kiro-cli.exe`, locatorTestPlain)
		return
	}
	home := locatorTestHomes[goos]
	r.env["PATH"] = "/usr/local/bin"
	r.env["HOME"] = home
	r.fs.add("/usr/local/bin/kiro-cli", locatorTestExec)
	r.fs.add(home+"/.local/bin/kiro-cli", locatorTestExec)
}

func (r *locatorTestRig) expectFound(t *testing.T, wantPath string, wantSource LocationSource) {
	t.Helper()
	got, err := r.loc.Locate()
	if err != nil {
		t.Fatalf("Locate 失败：%v", err)
	}
	if got.Path != wantPath || got.Source != wantSource {
		t.Fatalf("Locate = %+v，期望 Path=%q Source=%q", got, wantPath, wantSource)
	}
}

func (r *locatorTestRig) expectError(t *testing.T, wantCode LocateCode, wantReason LocateReason) *LocateError {
	t.Helper()
	got, err := r.loc.Locate()
	var le *LocateError
	if !errors.As(err, &le) {
		t.Fatalf("Locate = %+v, %v，期望 *LocateError", got, err)
	}
	if le.Code != wantCode || le.Reason != wantReason {
		t.Fatalf("错误 Code=%q Reason=%q（%v），期望 Code=%q Reason=%q", le.Code, le.Reason, le, wantCode, wantReason)
	}
	if got != (Location{}) {
		t.Fatalf("失败时 Location 应为零值：%+v", got)
	}
	return le
}

// locatorTestNoHome 断言 s 不含合成用户名 alice，即不含完整的用户目录路径。
func locatorTestNoHome(t *testing.T, what, s string) {
	t.Helper()
	if strings.Contains(strings.ToLower(s), "alice") {
		t.Fatalf("%s含完整的用户目录路径：%q", what, s)
	}
}

// 覆盖：需求 3.2（PATH 中没有时使用平台默认安装位置：Windows 为 %LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe，
// macOS 与 Linux 为 ~/.local/bin/kiro-cli；Windows 上不要求执行权限位）
func TestLocatorDefaultLocationPerPlatform(t *testing.T) {
	cases := []struct {
		goos string
		env  map[string]string
		path string
		mode fs.FileMode
	}{
		{
			goos: "windows",
			env:  map[string]string{"LOCALAPPDATA": `C:\Users\alice\AppData\Local`, "PATH": `C:\Windows\System32;C:\Windows`, "PATHEXT": ".COM;.EXE;.BAT;.CMD"},
			path: `C:\Users\alice\AppData\Local\Kiro-Cli\kiro-cli.exe`,
			mode: locatorTestPlain,
		},
		{
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice", "PATH": "/usr/bin:/bin"},
			path: "/Users/alice/.local/bin/kiro-cli",
			mode: locatorTestExec,
		},
		{
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", "PATH": "/usr/bin:/bin"},
			path: "/home/alice/.local/bin/kiro-cli",
			mode: locatorTestExec,
		},
	}
	for _, c := range cases {
		t.Run(c.goos, func(t *testing.T) {
			r := newLocatorTestRig(c.goos, c.env)
			r.fs.add(c.path, c.mode)
			r.expectFound(t, c.path, LocationSourceDefault)
		})
	}
}

// 覆盖：需求 3.2（先查 PATH 再查默认位置；跳过空项、相对路径项、目录与没有执行权限的文件；
// Windows 上去掉 PATH 项的引号，并在每个目录中按 PATHEXT 的顺序尝试扩展名）
func TestLocatorPrefersPATH(t *testing.T) {
	cases := []struct {
		goos  string
		env   map[string]string
		files map[string]fs.FileMode
		want  string
	}{
		{
			goos: "windows",
			env: map[string]string{
				"LOCALAPPDATA": `C:\Users\alice\AppData\Local`,
				"PATH":         `tools;;"C:\Program Files\Kiro CLI";C:\bin`,
				"PATHEXT":      ".COM;.EXE;.CMD",
			},
			files: map[string]fs.FileMode{
				`tools\kiro-cli.exe`:                                 locatorTestPlain, // 相对路径项
				`C:\Program Files\Kiro CLI\kiro-cli.exe`:             locatorTestDir,   // 目录
				`C:\Program Files\Kiro CLI\kiro-cli.cmd`:             locatorTestPlain,
				`C:\bin\kiro-cli.exe`:                                locatorTestPlain,
				`C:\Users\alice\AppData\Local\Kiro-Cli\kiro-cli.exe`: locatorTestPlain,
			},
			want: `C:\Program Files\Kiro CLI\kiro-cli.cmd`,
		},
		{
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", "PATH": ":bin:/opt/kiro:/usr/local/bin/"},
			files: map[string]fs.FileMode{
				"bin/kiro-cli":                    locatorTestExec,  // 相对路径项
				"/opt/kiro/kiro-cli":              locatorTestPlain, // 没有执行权限
				"/usr/local/bin/kiro-cli":         locatorTestExec,
				"/home/alice/.local/bin/kiro-cli": locatorTestExec,
			},
			want: "/usr/local/bin/kiro-cli",
		},
		{
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice", "PATH": "/opt/homebrew/bin:/usr/bin"},
			files: map[string]fs.FileMode{
				"/opt/homebrew/bin/kiro-cli":       locatorTestExec,
				"/Users/alice/.local/bin/kiro-cli": locatorTestExec,
			},
			want: "/opt/homebrew/bin/kiro-cli",
		},
	}
	for _, c := range cases {
		t.Run(c.goos, func(t *testing.T) {
			r := newLocatorTestRig(c.goos, c.env)
			for p, mode := range c.files {
				r.fs.add(p, mode)
			}
			r.expectFound(t, c.want, LocationSourcePATH)
		})
	}
}

// 覆盖：需求 3.2（Windows 的 PATH 查找遵循 PATHEXT；PATHEXT 未设置时尝试 .com、.exe、.bat 与 .cmd）
func TestLocatorWindowsPATHEXT(t *testing.T) {
	cases := []struct {
		name    string
		pathext string
		found   bool
	}{
		{"未设置", "", true},
		{"含 .CMD", ".EXE;.CMD", true},
		{"不含 .CMD", ".COM;.EXE", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newLocatorTestRig("windows", map[string]string{"PATH": `C:\tools`})
			if c.pathext != "" {
				r.env["PATHEXT"] = c.pathext
			}
			r.fs.add(`C:\tools\kiro-cli.cmd`, locatorTestPlain)
			if c.found {
				r.expectFound(t, `C:\tools\kiro-cli.cmd`, LocationSourcePATH)
			} else {
				r.expectError(t, LocateProgramNotFound, "")
			}
		})
	}
}

// 覆盖：需求 3.1（PRISM_KIRO_CLI 已设置时使用它指定的文件，优先于 PATH 与默认位置；去掉值首尾的
// 空白与包住整个值的双引号；只有空白时视为未设置）
func TestLocatorOverride(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		r := newLocatorTestRig("linux", map[string]string{EnvKiroCLI: "/opt/kiro/bin/kiro-cli"})
		r.installElsewhere("linux")
		r.fs.add("/opt/kiro/bin/kiro-cli", locatorTestExec)
		r.expectFound(t, "/opt/kiro/bin/kiro-cli", LocationSourceOverride)
	})
	t.Run("windows 带引号且不要求执行权限位", func(t *testing.T) {
		r := newLocatorTestRig("windows", map[string]string{EnvKiroCLI: ` "D:\Kiro CLI\kiro-cli.exe" `})
		r.installElsewhere("windows")
		r.fs.add(`D:\Kiro CLI\kiro-cli.exe`, locatorTestPlain)
		r.expectFound(t, `D:\Kiro CLI\kiro-cli.exe`, LocationSourceOverride)
	})
	t.Run("只有空白视为未设置", func(t *testing.T) {
		r := newLocatorTestRig("darwin", map[string]string{EnvKiroCLI: " \t "})
		r.installElsewhere("darwin")
		r.expectFound(t, "/usr/local/bin/kiro-cli", LocationSourcePATH)
	})
}

// 覆盖：需求 3.3、3.1（PRISM_KIRO_CLI 指向的文件不存在、是目录、没有执行权限或不是绝对路径时返回
// location_invalid，不改查 PATH 与默认位置；说明指出 PRISM_KIRO_CLI，路径经脱敏不含用户目录）
func TestLocatorOverrideInvalid(t *testing.T) {
	cases := []struct {
		name     string
		goos     string
		override string
		mode     fs.FileMode // 为 0 时不创建该文件
		reason   LocateReason
		shown    string // 说明中脱敏后的值
	}{
		{"windows 文件不存在", "windows", `C:\Users\alice\AppData\Local\Kiro-Cli\kiro.exe`, 0, LocateReasonMissing, `~\AppData\Local\Kiro-Cli\kiro.exe`},
		{"windows 指向目录", "windows", `C:\Users\alice\AppData\Local\Kiro-Cli`, locatorTestDir, LocateReasonDirectory, `~\AppData\Local\Kiro-Cli`},
		{"windows 相对路径", "windows", `Kiro-Cli\kiro-cli.exe`, locatorTestPlain, LocateReasonNotAbsolute, `Kiro-Cli\kiro-cli.exe`},
		{"windows 盘符相对路径", "windows", `C:kiro-cli.exe`, locatorTestPlain, LocateReasonNotAbsolute, `C:kiro-cli.exe`},
		{"linux 没有执行权限", "linux", "/home/alice/bin/kiro-cli", locatorTestPlain, LocateReasonNotExecutable, "~/bin/kiro-cli"},
		{"linux 指向目录", "linux", "/home/alice/.local/bin", locatorTestDir, LocateReasonDirectory, "~/.local/bin"},
		{"darwin 文件不存在", "darwin", "/Users/alice/.local/bin/kiro", 0, LocateReasonMissing, "~/.local/bin/kiro"},
		{"darwin 未展开的 ~", "darwin", "~/.local/bin/kiro-cli", 0, LocateReasonNotAbsolute, "~/.local/bin/kiro-cli"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newLocatorTestRig(c.goos, map[string]string{EnvKiroCLI: c.override})
			r.installElsewhere(c.goos)
			if c.mode != 0 {
				r.fs.add(c.override, c.mode)
			}
			msg := r.expectError(t, LocateLocationInvalid, c.reason).Error()
			if !strings.Contains(msg, EnvKiroCLI) || !strings.Contains(msg, c.shown) {
				t.Fatalf("说明应含 %s 与 %q：%q", EnvKiroCLI, c.shown, msg)
			}
			locatorTestNoHome(t, "说明", msg)
		})
	}
}

// 覆盖：需求 3.4（PRISM_KIRO_CLI 未设置，PATH 与默认位置都没有可用的 kiro-cli 时返回 program_not_found；
// 说明给出默认安装位置的写法、不含用户目录；PATH、HOME 或 LOCALAPPDATA 未设置时同样如此）
func TestLocatorProgramNotFound(t *testing.T) {
	cases := []struct {
		name  string
		goos  string
		env   map[string]string
		files map[string]fs.FileMode
		hint  string
	}{
		{
			name: "windows",
			goos: "windows",
			env:  map[string]string{"LOCALAPPDATA": `C:\Users\alice\AppData\Local`, "PATH": `C:\Users\alice\bin;C:\Windows`},
			hint: `%LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe`,
		},
		{name: "windows 未设置环境变量", goos: "windows", hint: `%LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe`},
		{
			name: "darwin 目录与没有执行权限的文件不算",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice", "PATH": "/Users/alice/bin:/usr/bin"},
			files: map[string]fs.FileMode{
				"/usr/bin/kiro-cli":                locatorTestDir,
				"/Users/alice/.local/bin/kiro-cli": locatorTestPlain,
			},
			hint: "~/.local/bin/kiro-cli",
		},
		{name: "linux 未设置环境变量", goos: "linux", hint: "~/.local/bin/kiro-cli"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newLocatorTestRig(c.goos, c.env)
			for p, mode := range c.files {
				r.fs.add(p, mode)
			}
			msg := r.expectError(t, LocateProgramNotFound, "").Error()
			if !strings.Contains(msg, c.hint) {
				t.Fatalf("说明应含默认安装位置 %q：%q", c.hint, msg)
			}
			locatorTestNoHome(t, "说明", msg)
		})
	}
}

// 覆盖：需求 3.5（没有找到时每次 Locate 都重新查找，安装或修正后立即恢复；找到后缓存，只确认缓存的
// 文件仍可执行，文件消失或 PRISM_KIRO_CLI 变化时重新定位；结果不变时不重复写日志，日志不含用户目录）
func TestLocatorRecovers(t *testing.T) {
	const (
		atDefault  = "/home/alice/.local/bin/kiro-cli"
		inPATH     = "/usr/local/bin/kiro-cli"
		atOverride = "/opt/kiro/kiro-cli"
	)
	r := newLocatorTestRig("linux", map[string]string{"HOME": "/home/alice", "PATH": "/usr/local/bin"})

	r.expectError(t, LocateProgramNotFound, "")
	r.expectError(t, LocateProgramNotFound, "")

	r.fs.add(atDefault, locatorTestExec) // 安装到默认位置
	r.expectFound(t, atDefault, LocationSourceDefault)

	before := r.fs.stats
	r.expectFound(t, atDefault, LocationSourceDefault)
	if n := r.fs.stats - before; n != 1 {
		t.Fatalf("命中缓存时 Stat 了 %d 次，期望只确认缓存的文件（1 次）", n)
	}

	r.fs.remove(atDefault) // 缓存的文件消失，改装到 PATH
	r.fs.add(inPATH, locatorTestExec)
	r.expectFound(t, inPATH, LocationSourcePATH)

	r.env[EnvKiroCLI] = atOverride // 覆盖变量指向尚不存在的文件：不使用缓存，也不改查 PATH
	r.expectError(t, LocateLocationInvalid, LocateReasonMissing)
	r.fs.add(atOverride, locatorTestExec)
	r.expectFound(t, atOverride, LocationSourceOverride)

	delete(r.env, EnvKiroCLI) // 取消覆盖变量
	r.expectFound(t, inPATH, LocationSourcePATH)

	r.fs.remove(inPATH) // 全部卸载
	r.expectError(t, LocateProgramNotFound, "")

	logs := r.log.String()
	if n := strings.Count(logs, "未找到可用的 Kiro CLI"); n != 3 {
		t.Errorf("失败日志 %d 条，期望 3 条（结果不变时不重复记录）：\n%s", n, logs)
	}
	if n := strings.Count(logs, "已找到 Kiro CLI"); n != 4 {
		t.Errorf("找到日志 %d 条，期望 4 条：\n%s", n, logs)
	}
	locatorTestNoHome(t, "日志", logs)
}

// 覆盖：需求 3.2、3.5（使用真实文件系统与 os.Stat：先在 PATH 中找到；macOS 与 Linux 上去掉执行权限后
// 不再可用；删除后改用默认安装位置。环境变量仍然注入，不读取本机的 PATH 与 %LOCALAPPDATA%）
func TestLocatorRealFileSystem(t *testing.T) {
	root := t.TempDir()
	pathDir := filepath.Join(root, "bin")
	base := filepath.Join(root, "base")
	env := map[string]string{"PATH": pathDir}
	var inPATH, atDefault string
	if runtime.GOOS == "windows" {
		env["PATHEXT"] = ".COM;.EXE"
		env["LOCALAPPDATA"] = base
		inPATH = filepath.Join(pathDir, "kiro-cli.exe")
		atDefault = filepath.Join(base, "Kiro-Cli", "kiro-cli.exe")
	} else {
		env["HOME"] = base
		inPATH = filepath.Join(pathDir, "kiro-cli")
		atDefault = filepath.Join(base, ".local", "bin", "kiro-cli")
	}
	install := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	red := redact.New(root)
	loc := NewLocator(LocatorConfig{
		Getenv:   func(k string) string { return env[k] },
		Redactor: red,
		Logger:   redact.NewLogger(io.Discard, red),
	})
	expect := func(wantPath string, wantSource LocationSource, wantCode LocateCode) {
		t.Helper()
		got, err := loc.Locate()
		var le *LocateError
		switch {
		case wantCode != "":
			if !errors.As(err, &le) || le.Code != wantCode {
				t.Fatalf("Locate = %+v, %v，期望 %s", got, err, wantCode)
			}
		case err != nil || got.Path != wantPath || got.Source != wantSource:
			t.Fatalf("Locate = %+v, %v，期望 Path=%q Source=%q", got, err, wantPath, wantSource)
		}
	}

	expect("", "", LocateProgramNotFound)
	install(inPATH)
	expect(inPATH, LocationSourcePATH, "")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(inPATH, 0o644); err != nil {
			t.Fatal(err)
		}
		expect("", "", LocateProgramNotFound)
		if err := os.Chmod(inPATH, 0o755); err != nil {
			t.Fatal(err)
		}
		expect(inPATH, LocationSourcePATH, "")
	}
	if err := os.Remove(inPATH); err != nil {
		t.Fatal(err)
	}
	install(atDefault)
	expect(atDefault, LocationSourceDefault, "")
}
