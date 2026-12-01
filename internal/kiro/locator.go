package kiro

import (
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// EnvKiroCLI 是显式指定 kiro-cli 可执行文件路径的环境变量（Path_Override_Variable，需求 3.1），
// 由 Hub 经 plugin_env 或 plugins.kiro.env 透传给插件。
const EnvKiroCLI = "PRISM_KIRO_CLI"

// locatorProgram 是在 PATH 与平台默认位置中查找的程序名。Windows 上在 PATH 中查找时依次加上
// PATHEXT 中的扩展名。
const locatorProgram = "kiro-cli"

// locatorDefaultPATHEXT 是 PATHEXT 未设置时尝试的扩展名，与 os/exec 一致。
var locatorDefaultPATHEXT = []string{".com", ".exe", ".bat", ".cmd"}

// LocationSource 说明 kiro-cli 是从哪里找到的。
type LocationSource string

const (
	LocationSourceOverride LocationSource = "override" // 环境变量 PRISM_KIRO_CLI
	LocationSourcePATH     LocationSource = "path"     // PATH
	LocationSourceDefault  LocationSource = "default"  // 平台默认安装位置
)

// Location 是找到的 kiro-cli 可执行文件。
type Location struct {
	// Path 是可执行文件的绝对路径，未脱敏。Supervisor 以它启动 kiro-cli，诊断以它作为
	// `kiro-cli --version` 结果的缓存键；写日志或返回给 Hub 之前必须经 internal/redact 脱敏。
	Path   string
	Source LocationSource
}

// LocateCode 区分定位失败的两种情形，取值与 Agent_Diagnostic 的 code 相同（需求 3.3、3.4），
// 诊断映射可直接使用 string(code)。
type LocateCode string

const (
	// LocateLocationInvalid 表示 PRISM_KIRO_CLI 已设置，但指向的文件不存在或不可执行（需求 3.3）。
	LocateLocationInvalid LocateCode = "location_invalid"
	// LocateProgramNotFound 表示 PRISM_KIRO_CLI 未设置，PATH 与平台默认安装位置都没有 kiro-cli（需求 3.4）。
	LocateProgramNotFound LocateCode = "program_not_found"
)

// LocateReason 细分 location_invalid 的原因；program_not_found 时为空。
type LocateReason string

const (
	LocateReasonNotAbsolute   LocateReason = "not_absolute"   // 不是绝对路径
	LocateReasonMissing       LocateReason = "missing"        // 文件不存在或无法访问
	LocateReasonDirectory     LocateReason = "directory"      // 指向目录
	LocateReasonNotExecutable LocateReason = "not_executable" // 没有执行权限位（只在 macOS 与 Linux 上出现）
)

// locatorProblems 是各原因在错误说明中的中文描述。
var locatorProblems = map[LocateReason]string{
	LocateReasonNotAbsolute:   "不是绝对路径",
	LocateReasonMissing:       "指向的文件不存在或无法访问",
	LocateReasonDirectory:     "指向的是目录，不是 kiro-cli 可执行文件",
	LocateReasonNotExecutable: "指向的文件没有执行权限",
}

// LocateError 是 Locate 失败时返回的错误。Error 返回中文说明：location_invalid 时含变量名
// PRISM_KIRO_CLI 与脱敏后的路径，program_not_found 时含平台默认安装位置的写法。说明都不含
// 完整的用户目录路径，诊断可以直接放进 detail。
type LocateError struct {
	Code   LocateCode
	Reason LocateReason
	msg    string
}

// Error 返回中文说明。
func (e *LocateError) Error() string { return e.msg }

// LocatorConfig 是 Locator 的依赖，零值字段使用真实实现。测试注入平台、环境变量与文件状态，
// 不读取本机的环境变量、PATH 与 %LOCALAPPDATA%。
type LocatorConfig struct {
	// GOOS 决定 PATH 的分隔符、PATHEXT、绝对路径与可执行文件的判断，以及默认安装位置；
	// 默认 runtime.GOOS。
	GOOS string
	// Getenv 读取 PRISM_KIRO_CLI、PATH、PATHEXT、LOCALAPPDATA 与 HOME，默认 os.Getenv。
	Getenv func(string) string
	// Stat 返回文件状态（跟随符号链接），默认 os.Stat。
	Stat func(string) (fs.FileInfo, error)
	// Redactor 脱敏 LocateError 中的路径，nil 时用 redact.Default()。
	Redactor *redact.Redactor
	// Logger 记录定位结果的变化，nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
}

// Locator 定位 kiro-cli（需求 3）。PRISM_KIRO_CLI 已设置时只使用它指定的文件，无效时也不改查
// 其他位置；未设置时先查 PATH，再查平台默认安装位置。
//
// 找到后缓存结果，之后每次 Locate 只确认缓存的文件仍然可执行；文件不再可用，或 PRISM_KIRO_CLI
// 的值变化时重新查找。没有找到时不缓存，每次 Locate 都重新查找（需求 3.5）。并发安全。
type Locator struct {
	goos   string
	getenv func(string) string
	stat   func(string) (fs.FileInfo, error)
	red    *redact.Redactor
	log    *redact.Logger

	mu       sync.Mutex
	found    Location // 缓存的结果；Path 为空表示没有
	foundFor string   // 得到 found 时 PRISM_KIRO_CLI 整理后的值
	lastNote string   // 最近一次写入日志的结果，结果不变时不重复记录
}

// NewLocator 返回按 cfg 查找 kiro-cli 的 Locator。
func NewLocator(cfg LocatorConfig) *Locator {
	l := &Locator{goos: cfg.GOOS, getenv: cfg.Getenv, stat: cfg.Stat, red: cfg.Redactor, log: cfg.Logger}
	if l.goos == "" {
		l.goos = runtime.GOOS
	}
	if l.getenv == nil {
		l.getenv = os.Getenv
	}
	if l.stat == nil {
		l.stat = os.Stat
	}
	return l
}

// Locate 返回 kiro-cli 的位置，失败时返回 *LocateError。
func (l *Locator) Locate() (Location, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	override := locatorCleanOverride(l.getenv(EnvKiroCLI))
	if l.found.Path != "" {
		if override == l.foundFor && l.executable(l.found.Path) {
			return l.found, nil
		}
		l.found, l.foundFor = Location{}, ""
	}
	loc, lerr := l.search(override)
	l.note(loc, lerr)
	if lerr != nil {
		return Location{}, lerr
	}
	l.found, l.foundFor = loc, override
	return loc, nil
}

// search 按需求 3.1、3.2 的顺序查找一次，不使用缓存。
func (l *Locator) search(override string) (Location, *LocateError) {
	if override != "" {
		if reason := l.checkOverride(override); reason != "" {
			return Location{}, &LocateError{
				Code:   LocateLocationInvalid,
				Reason: reason,
				msg:    fmt.Sprintf("环境变量 %s %s：%s", EnvKiroCLI, locatorProblems[reason], l.red.Text(override)),
			}
		}
		return Location{Path: override, Source: LocationSourceOverride}, nil
	}
	if p := l.lookPath(); p != "" {
		return Location{Path: p, Source: LocationSourcePATH}, nil
	}
	if p := l.defaultPath(); p != "" && l.executable(p) {
		return Location{Path: p, Source: LocationSourceDefault}, nil
	}
	return Location{}, &LocateError{
		Code: LocateProgramNotFound,
		msg:  fmt.Sprintf("在 PATH 与默认安装位置（%s）中都没有找到 kiro-cli", l.defaultHint()),
	}
}

// checkOverride 检查 PRISM_KIRO_CLI 指定的文件，可用时返回空原因。
func (l *Locator) checkOverride(p string) LocateReason {
	if !l.isAbs(p) {
		return LocateReasonNotAbsolute
	}
	info, err := l.stat(p)
	switch {
	case err != nil:
		return LocateReasonMissing
	case info.IsDir():
		return LocateReasonDirectory
	case !l.executableMode(info):
		return LocateReasonNotExecutable
	}
	return ""
}

// lookPath 按 PATH 的顺序查找 kiro-cli，规则与 os/exec 的 LookPath 一致：Windows 上在每个目录中
// 依次尝试 PATHEXT 中的扩展名；跳过空项与相对路径项，不执行当前目录中的程序。找不到时返回空串。
func (l *Locator) lookPath() string {
	var names []string
	if l.goos == "windows" {
		for _, ext := range l.pathExts() {
			names = append(names, locatorProgram+ext)
		}
	} else {
		names = []string{locatorProgram}
	}
	for _, dir := range l.splitList(l.getenv("PATH")) {
		if !l.isAbs(dir) {
			continue
		}
		for _, name := range names {
			if p := l.join(dir, name); l.executable(p) {
				return p
			}
		}
	}
	return ""
}

// defaultPath 返回平台默认安装位置（需求 3.2）：Windows 为 %LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe，
// macOS 与 Linux 为 ~/.local/bin/kiro-cli，其中 ~ 取 HOME（与 os.UserHomeDir 在这两个平台上相同）。
// 对应的环境变量未设置或不是绝对路径时返回空串。
func (l *Locator) defaultPath() string {
	if l.goos == "windows" {
		if base := l.getenv("LOCALAPPDATA"); l.isAbs(base) {
			return l.join(base, `Kiro-Cli\kiro-cli.exe`)
		}
		return ""
	}
	if home := l.getenv("HOME"); l.isAbs(home) {
		return l.join(home, ".local/bin/kiro-cli")
	}
	return ""
}

// defaultHint 返回写进错误说明的默认安装位置，用环境变量与 ~ 的写法，不展开成含用户名的路径。
func (l *Locator) defaultHint() string {
	if l.goos == "windows" {
		return `%LOCALAPPDATA%\Kiro-Cli\kiro-cli.exe`
	}
	return "~/.local/bin/kiro-cli"
}

// executable 报告 p 是否是可执行文件：存在且不是目录，macOS 与 Linux 上还要有执行权限位。
func (l *Locator) executable(p string) bool {
	info, err := l.stat(p)
	return err == nil && !info.IsDir() && l.executableMode(info)
}

// executableMode 检查执行权限位。与 os/exec 的 LookPath 一致，Windows 上不检查：os.Stat 在
// Windows 上不报告执行位。
func (l *Locator) executableMode(info fs.FileInfo) bool {
	return l.goos == "windows" || info.Mode().Perm()&0o111 != 0
}

// pathExts 返回 Windows 上依次尝试的扩展名：PATHEXT 中的各项转为小写并补上开头的点，
// PATHEXT 未设置或没有有效项时用 locatorDefaultPATHEXT。
func (l *Locator) pathExts() []string {
	var exts []string
	for _, e := range strings.Split(strings.ToLower(l.getenv("PATHEXT")), ";") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if e[0] != '.' {
			e = "." + e
		}
		exts = append(exts, e)
	}
	if len(exts) == 0 {
		return locatorDefaultPATHEXT
	}
	return exts
}

// splitList 按 l.goos 拆分 PATH，与运行平台无关。Windows 上以 ; 分隔，引号内的 ; 不算分隔符，
// 并去掉引号（与 filepath.SplitList 在 Windows 上的规则相同）；其他平台以 : 分隔。
func (l *Locator) splitList(list string) []string {
	if list == "" {
		return nil
	}
	if l.goos != "windows" {
		return strings.Split(list, ":")
	}
	var out []string
	start, quoted := 0, false
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				out = append(out, list[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, list[start:])
	for i, s := range out {
		out[i] = strings.ReplaceAll(s, `"`, "")
	}
	return out
}

// isAbs 按 l.goos 判断 p 是否为绝对路径，与运行平台无关。Windows 上接受带盘符的路径（C:\dir、
// C:/dir），以及至少有两段名称的 UNC 与设备路径（\\server\share、\\?\C:\dir）；其他平台要求以 / 开头。
func (l *Locator) isAbs(p string) bool {
	if l.goos != "windows" {
		return strings.HasPrefix(p, "/")
	}
	isSlash := func(c byte) bool { return c == '\\' || c == '/' }
	isLetter := func(c byte) bool { c |= 0x20; return 'a' <= c && c <= 'z' }
	if len(p) >= 3 && isLetter(p[0]) && p[1] == ':' && isSlash(p[2]) {
		return true
	}
	if len(p) >= 2 && isSlash(p[0]) && isSlash(p[1]) {
		parts := strings.FieldsFunc(p[2:], func(r rune) bool { return r == '\\' || r == '/' })
		return len(parts) >= 2
	}
	return false
}

// join 把 name 接在目录 dir 之后，按 l.goos 使用分隔符，与运行平台无关。
func (l *Locator) join(dir, name string) string {
	if l.goos == "windows" {
		return strings.TrimRight(dir, `\/`) + `\` + name
	}
	return strings.TrimRight(dir, "/") + "/" + name
}

// note 在定位结果与上次不同时写一条中文日志；probe 会频繁调用 Locate，结果不变时不重复记录。
func (l *Locator) note(loc Location, lerr *LocateError) {
	key := "found\x00" + string(loc.Source) + "\x00" + loc.Path
	if lerr != nil {
		key = "failed\x00" + lerr.msg
	}
	if key == l.lastNote {
		return
	}
	l.lastNote = key
	if lerr != nil {
		l.log.Warn("未找到可用的 Kiro CLI", redact.String("code", string(lerr.Code)), redact.Err(lerr))
		return
	}
	l.log.Info("已找到 Kiro CLI", redact.String("source", string(loc.Source)), redact.String("path", loc.Path))
}

// locatorCleanOverride 整理 PRISM_KIRO_CLI 的值：去掉首尾空白，以及包住整个值的一对双引号
// （Windows 资源管理器“复制为路径”得到的值带引号）。结果为空表示未设置。
func locatorCleanOverride(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = strings.TrimSpace(v[1 : len(v)-1])
	}
	return v
}
