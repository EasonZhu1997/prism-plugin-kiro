// validate_manifest 按 JSON Schema 严格校验插件 Manifest（pluginbridge-plugin.yaml）与发布元数据
// （plugin-release.json）。
//
// 用法：
//
//	go run ./conformance/validate_manifest [-schema <schema 文件>] -manifest <待校验文件>
//
// 省略 -schema 时使用 go.mod 锁定版本 SDK 的 conformance/manifest.schema.json。SDK 目录由
// go list -m -f {{.Dir}} github.com/Rokid-Prism/prism-plugin-sdk 从 Go 模块缓存取得，不读取相邻目录的 SDK
// checkout；校验 plugin-release.json 时用 -schema 指定该目录下的 conformance/plugin-release.schema.json。
// 没有任何豁免参数，schema 不允许的字段一律报错。
//
// 校验器是 JSON Schema draft 2020-12 子集的通用解释器，规则全部来自 schema 文档，不硬编码字段。支持的关键字为
// $ref（文档内）、$defs、type、const、enum、pattern、minLength、maxLength、minimum、properties、required、
// additionalProperties、items、minItems 与 uniqueItems，另外接受不影响结果的注解关键字（$schema、$id、title、
// description 等）。schema 含其他关键字时直接报错，不会把没有执行的约束当作通过。pattern 中的 \s、\S 与 .
// 按 ECMA-262 的字符集执行，与 SDK 官方校验器（Ajv）一致。
//
// 扩展名为 .json 的文件按 JSON 解析，其余按 YAML 解析。YAML 由 gopkg.in/yaml.v3 直接读取：只允许一个文档，
// 同一映射中的重复键一律拒绝；null、布尔与数值按 yaml.v3 识别，其余标量（包括时间戳样式的值）保留为字符串。
//
// 退出码：0 表示通过；1 表示文件不符合 schema（包括 YAML 或 JSON 解析失败与重复键），每处问题输出一行中文
// 原因与字段路径；2 表示参数、文件读取或 schema 本身有问题。全部输出写到 stderr，路径中的用户主目录写作 ~。
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 退出码。
const (
	exitOK      = 0
	exitInvalid = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run 执行一次校验并返回退出码，全部输出写到 out。
func run(args []string, out io.Writer) int {
	flags := flag.NewFlagSet("validate_manifest", flag.ContinueOnError)
	flags.SetOutput(out)
	schemaPath := flags.String("schema", "", "JSON Schema 文件；留空时使用 go.mod 锁定版本 SDK 的 conformance/manifest.schema.json")
	target := flags.String("manifest", "", "待校验的文件（必填）：Manifest 或 plugin-release.json；扩展名为 .json 时按 JSON 解析，否则按 YAML 解析")
	flags.Usage = func() {
		fmt.Fprintln(out, "用法：go run ./conformance/validate_manifest [-schema <schema 文件>] -manifest <待校验文件>")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	switch {
	case flags.NArg() > 0:
		fmt.Fprintf(out, "validate_manifest：不接受位置参数：%s\n", strings.Join(flags.Args(), " "))
		flags.Usage()
		return exitUsage
	case *target == "":
		fmt.Fprintln(out, "validate_manifest：缺少 -manifest（待校验的文件）")
		flags.Usage()
		return exitUsage
	}
	if *schemaPath == "" {
		dir, err := lockedSDKDir()
		if err != nil {
			fmt.Fprintf(out, "validate_manifest：未指定 -schema，且无法定位 go.mod 锁定版本的 SDK：%v\n", err)
			return exitUsage
		}
		*schemaPath = filepath.Join(dir, "conformance", "manifest.schema.json")
	}
	schemaName, targetName := displayPath(*schemaPath), displayPath(*target)

	s, err := loadSchema(*schemaPath)
	if err != nil {
		fmt.Fprintf(out, "validate_manifest：schema %s 不可用：%v\n", schemaName, err)
		return exitUsage
	}
	problems, err := checkFile(s, *target)
	if err != nil {
		fmt.Fprintf(out, "validate_manifest：无法读取 %s：%v\n", targetName, pathError(err))
		return exitUsage
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(out, "不通过  %s：%s\n", p.path, p.message)
		}
		fmt.Fprintf(out, "validate_manifest：%s 不符合 %s，共 %d 处问题\n", targetName, schemaName, len(problems))
		return exitInvalid
	}
	fmt.Fprintf(out, "validate_manifest：%s 符合 %s（严格校验，schema 的全部关键字均已执行）\n", targetName, schemaName)
	return exitOK
}

// displayPath 把路径开头的用户主目录写作 ~，避免在控制台与 CI 日志中写出本机用户名。Windows 上主目录还可能以 8.3
// 短路径出现（系统临时目录 %TEMP% 常以这种形式给出，t.TempDir 与 os.TempDir 的结果随之如此），因此同时识别它；
// Windows 上的比较不区分大小写，并把正斜杠与反斜杠视为同一种分隔符。
func displayPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	for _, h := range []string{home, shortPath(home)} {
		if rest, ok := cutHomePrefix(p, h); ok {
			return "~" + rest
		}
	}
	return p
}

// cutHomePrefix 在 p 以主目录 home 开头（之后紧跟路径分隔符或到达结尾）时返回其余部分。
func cutHomePrefix(p, home string) (string, bool) {
	if home == "" || len(p) < len(home) {
		return "", false
	}
	prefix := p[:len(home)]
	same := prefix == home
	if !same && runtime.GOOS == "windows" {
		same = strings.EqualFold(filepath.ToSlash(prefix), filepath.ToSlash(home))
	}
	if !same || (len(p) > len(home) && !os.IsPathSeparator(p[len(home)])) {
		return "", false
	}
	return p[len(home):], true
}

// pathError 去掉 *fs.PathError 中重复的路径（其中可能含用户主目录），只留下原因。
func pathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
