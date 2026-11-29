package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 覆盖：需求 21.5（参数错误或插件不可用时以退出码 2 结束并输出中文原因，不进行任何构建；-h 输出用法并以 0 结束）。
func TestUsageErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"用法", []string{"-h"}, exitPass, "用法：go run ./conformance/runner"},
		{"同时指定插件与插件包", []string{"-plugin", "x", "-plugin-pkg", "./y"}, exitUsage, "-plugin 与 -plugin-pkg 只能指定一个"},
		{"插件包为空", []string{"-plugin-pkg", ""}, exitUsage, "-plugin-pkg 不能为空"},
		{"时限无效", []string{"-timeout", "0s"}, exitUsage, "-timeout 必须大于 0"},
		{"位置参数", []string{"extra"}, exitUsage, "不接受位置参数"},
		{"插件不存在", []string{"-plugin", filepath.Join(dir, "missing")}, exitUsage, "插件可执行文件不可用"},
		{"插件是目录", []string{"-plugin", dir}, exitUsage, "是目录"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			code := run(tc.args, &out, &out)
			if code != tc.code || !strings.Contains(out.String(), tc.want) {
				t.Errorf("退出码 = %d，输出 = %q；应为 %d 且包含 %q", code, out.String(), tc.code, tc.want)
			}
			if strings.Contains(out.String(), "==> [") {
				t.Errorf("参数或插件无效时不应开始任何步骤：%q", out.String())
			}
		})
	}
}

// 覆盖：需求 2.5（runner 用锁定版本 SDK 的样例自检校验器：合法样例通过、非法样例被拒时自检通过；校验器把合法样例
// 判为不通过、把非法样例判为通过，或没能完成校验时，自检都必须失败，之后的 Manifest 校验结果才可信）。
func TestValidatorSelfCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过构建校验器")
	}
	var out bytes.Buffer
	r := &runner{ctx: context.Background(), opt: options{pluginPkg: defaultPluginPkg, timeout: defaultTimeout}, out: &out, errOut: &out, red: newRedactor()}
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.cleanup)
	if err := r.locateSDK(); err != nil {
		t.Fatal(err)
	}
	r.validator = filepath.Join(r.tmp, exeName("validate_manifest"))
	if err := r.build("校验器", validatorPkg, r.validator); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}

	if err := r.checkValidator(sdkValidFixture, sdkInvalidFixture); err != nil {
		t.Fatalf("SDK 的合法与非法样例应让自检通过：%v\n%s", err, out.String())
	}
	cases := []struct {
		name, valid, invalid, want string
	}{
		{"合法样例被拒", sdkInvalidFixture, sdkInvalidFixture, "应当通过"},
		{"非法样例被放行", sdkValidFixture, sdkValidFixture, "应当被拒绝"},
		{"非法样例无法读取", sdkValidFixture, "no-such-fixture.json", "没能完成"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := r.checkValidator(tc.valid, tc.invalid)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("自检应失败且原因包含 %q，实际：%v", tc.want, err)
			}
		})
	}
}

// 覆盖：需求 21.5（runner 的输出把用户主目录写作 ~，不在控制台与 CI 日志中写出本机用户目录）。
func TestRedactor(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 3 {
		t.Skip("没有可用的用户主目录")
	}
	leaks := []string{home, filepath.ToSlash(home)}
	in := "SDK 位于 " + filepath.Join(home, "go", "pkg", "mod") + "，临时目录 " + filepath.ToSlash(home) + "/tmp"
	if runtime.GOOS == "windows" {
		in += "，大写 " + strings.ToUpper(home) + `\x`
		if short := shortPath(home); short != "" {
			in += "，短路径 " + short + `\AppData\Local\Temp`
			leaks = append(leaks, short)
		}
	}
	got := newRedactor().apply(in)
	for _, leak := range leaks {
		if strings.Contains(strings.ToLower(got), strings.ToLower(leak)) {
			t.Errorf("脱敏结果仍含 %q：%q", leak, got)
		}
	}
	if !strings.Contains(got, "~") {
		t.Errorf("脱敏结果应把主目录写作 ~：%q", got)
	}
}
