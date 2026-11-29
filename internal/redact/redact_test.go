package redact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// 测试中的家目录、用户名、令牌、ARN 与邮箱都是合成值。

type textCase struct {
	name string
	in   string
	want string
}

func runTextCases(t *testing.T, r *Redactor, cases []textCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := r.Text(c.in)
			if got != c.want {
				t.Fatalf("Text(%q)\n got: %q\nwant: %q", c.in, got, c.want)
			}
			if again := r.Text(got); again != got {
				t.Fatalf("Text 不幂等：%q → %q", got, again)
			}
		})
	}
}

// 覆盖：需求 20.3、20.4（Windows 家目录：反斜杠、正斜杠、盘符与大小写、\\?\ 前缀、JSON 转义、紧贴中文）
func TestTextWindowsHome(t *testing.T) {
	r := New(`C:\Users\alice`)
	runTextCases(t, r, []textCase{
		{"反斜杠", `open C:\Users\alice\project\main.go: access denied`, `open ~\project\main.go: access denied`},
		{"盘符与路径小写", `c:\users\ALICE\.kiro\logs`, `~\.kiro\logs`},
		{"正斜杠", `C:/Users/alice/AppData/Local/Kiro-Cli/kiro-cli.exe`, `~/AppData/Local/Kiro-Cli/kiro-cli.exe`},
		{"混合分隔符", `C:/Users\alice/x`, `~/x`},
		{"扩展长度前缀", `\\?\C:\Users\alice\x`, `~\x`},
		{"file URL", `file:///C:/Users/alice/x.js:10:5`, `file:///~/x.js:10:5`},
		{"JSON 转义", `"cwd":"C:\\Users\\alice\\project"`, `"cwd":"~\\project"`},
		{"恰为家目录", `HOME=C:\Users\alice`, `HOME=~`},
		{"紧贴中文", `找不到C:\Users\alice\x失败`, `找不到~\x失败`},
		{"句末句号", `目录为 C:\Users\alice.`, `目录为 ~.`},
	})
}

// 覆盖：需求 20.3、20.4（家目录的边界：不替换只是前缀相同或嵌在其他路径中的目录）
func TestTextHomeBoundaries(t *testing.T) {
	runTextCases(t, New(`D:\Profiles\alice`), []textCase{
		{"家目录下的文件", `D:\Profiles\alice\notes.txt`, `~\notes.txt`},
		{"名称更长的兄弟目录", `D:\Profiles\alice-old\x`, `D:\Profiles\alice-old\x`},
		{"带扩展名的兄弟目录", `D:\Profiles\alice.bak`, `D:\Profiles\alice.bak`},
		{"盘符前紧贴字母", `XD:\Profiles\alice\x`, `XD:\Profiles\alice\x`},
	})
	runTextCases(t, New("/srv/alice"), []textCase{
		{"家目录下的文件", "/srv/alice/x", "~/x"},
		{"名称更长的兄弟目录", "/srv/alice2/x", "/srv/alice2/x"},
		{"嵌在其他路径中", "/data/srv/alice/x", "/data/srv/alice/x"},
	})
}

// 覆盖：需求 20.3、20.4（Unix 与 macOS 家目录、UNC 家目录与非 ASCII 用户名）
func TestTextUnixAndOtherHomes(t *testing.T) {
	runTextCases(t, New("/home/alice"), []textCase{
		{"Linux", "/home/alice/.kiro/logs/kiro.log", "~/.kiro/logs/kiro.log"},
		{"恰为家目录", "HOME=/home/alice", "HOME=~"},
		{"file URL", "file:///home/alice/x", "file://~/x"},
	})
	runTextCases(t, New("/Users/alice/"), []textCase{
		{"macOS（家目录带结尾分隔符）", "/Users/alice/Library/Logs", "~/Library/Logs"},
	})
	runTextCases(t, New(`\\fileserver\homes\alice`), []textCase{
		{"UNC", `\\fileserver\homes\alice\x`, `~\x`},
		{"UNC 正斜杠", `//fileserver/homes/alice/x`, `~/x`},
		{"UNC 扩展长度前缀", `\\?\UNC\fileserver\homes\alice\x`, `~\x`},
	})
	runTextCases(t, New(`C:\Users\张三`), []textCase{
		{"中文用户名", `C:\Users\张三\Desktop`, `~\Desktop`},
	})
	runTextCases(t, New(`C:\Users\alice`, "/home/alice"), []textCase{
		{"多个家目录", `C:\Users\alice\x 与 /home/alice/y`, `~\x 与 ~/y`},
	})
}

// 覆盖：需求 20.3、20.4（不知道家目录，或路径属于其他用户时，用户目录同样替换为 ~）
func TestTextOtherUserDirs(t *testing.T) {
	runTextCases(t, New(), []textCase{
		{"Windows", `C:\Users\bob\AppData\Local\Temp`, `~\AppData\Local\Temp`},
		{"Windows 正斜杠", `c:/users/bob/x`, `~/x`},
		{"8.3 短名", `C:\Users\BOBSMI~1\AppData`, `~\AppData`},
		{"WSL", "/mnt/c/Users/bob/x", "~/x"},
		{"macOS", "/Users/bob/Library", "~/Library"},
		{"Linux", "/home/bob/.config", "~/.config"},
		{"句末句号", `C:\Users\bob.`, `~.`},
		{"不是用户目录", "/data/home/bob/x", "/data/home/bob/x"},
		{"网页路径", "https://api.github.com/users/octocat", "https://api.github.com/users/octocat"},
		{"网页路径 home", "https://example.com/home/page", "https://example.com/home/page"},
	})
}

// 覆盖：需求 20.2（访问令牌）
func TestTextTokens(t *testing.T) {
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJlLXZhbHVlLTEyMw"
	runTextCases(t, New(), []textCase{
		{"JWT", "jwt=" + jwt + " 已过期", "jwt=" + tokenPlaceholder + " 已过期"},
		{"Authorization 头", "Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123", "Authorization: " + tokenPlaceholder},
		{"单独的 Bearer", `curl -H "Bearer abcdefghijklmnopqrstuvwx"`, `curl -H "Bearer ` + tokenPlaceholder + `"`},
		{"JSON 键", `{"accessToken":"aoaAAAAAGexample0123456789abcdefghijklmnopqrstuvwxyz","expiresAt":"2026-11-30T10:00:00Z"}`,
			`{"accessToken":"` + tokenPlaceholder + `","expiresAt":"2026-11-30T10:00:00Z"}`},
		{"JSON 字符串中转义的 JSON", `{\"refreshToken\":\"abc\"}`, `{\"refreshToken\":\"` + tokenPlaceholder + `\"}`},
		{"查询参数形式", "refresh_token=abc123def456&client_id=x", "refresh_token=" + tokenPlaceholder + "&client_id=x"},
		{"单引号值", "password='hunter2 hunter2'", "password='" + tokenPlaceholder + "'"},
		{"未闭合的引号", `"clientSecret": "abc`, `"clientSecret": "` + tokenPlaceholder + `"`},
		{"AWS 环境变量", "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "AWS_SECRET_ACCESS_KEY=" + tokenPlaceholder},
		{"AWS 访问密钥 ID", "key AKIAIOSFODNN7EXAMPLE", "key " + tokenPlaceholder},
		{"AWS SSO 令牌", "aoaAAAAAGexample0123456789abcdefghijklmnopqrstuvwxyz", tokenPlaceholder},
		{"GitHub 令牌", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", tokenPlaceholder},
		{"普通英文不受影响", "Authentication token is invalid: expired", "Authentication token is invalid: expired"},
		{"分页令牌不受影响", `{"nextToken":"abc"}`, `{"nextToken":"abc"}`},
	})
}

// 覆盖：需求 20.2（OAuth 授权 URL 与 URL 中的凭据）
func TestTextAuthURLs(t *testing.T) {
	runTextCases(t, New(), []textCase{
		{"设备授权", "请打开 https://view.awsapps.com/start/#/device?user_code=ABCD-EFGH 完成登录",
			"请打开 " + authURLPlaceholder + " 完成登录"},
		{"社交登录（句末句号保留）",
			"Open https://prod.us-east-1.auth.desktop.kiro.dev/login?idp=Google&redirect_uri=http%3A%2F%2Flocalhost%3A3128&code_challenge=abc123&state=xyz.",
			"Open " + authURLPlaceholder + "."},
		{"OIDC authorize", "https://oidc.us-east-1.amazonaws.com/authorize?response_type=code&client_id=abc",
			authURLPlaceholder},
		{"Identity Center 门户", "start URL: https://d-1234567890.awsapps.com/start", "start URL: " + authURLPlaceholder},
		{"隐式流回调", "http://localhost:3128/callback#access_token=abc&token_type=bearer", authURLPlaceholder},
		{"紧贴中文", "打开https://x.example/authorize?state=abc后继续", "打开" + authURLPlaceholder + "后继续"},
		{"URL 中的凭据", "https://x-access-token:ghp_abcdefghijklmnopqrstuvwxyz0123456789@github.com/owner/repo.git",
			"https://" + credPlaceholder + "@github.com/owner/repo.git"},
		{"文档 URL 不受影响", "请按 https://kiro.dev/docs/cli/installation/ 安装", "请按 https://kiro.dev/docs/cli/installation/ 安装"},
	})
}

// 覆盖：需求 20.2（图片与其他 base64 数据）
func TestTextBase64(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAgAAAAIAQMAAAD+wSzIAAAABlBMVEX///+/v7+jQ3Y5AAAADklEQVQI12P4AIX8EAgALgAD/aNpbtEAAAAASUVORK5CYII="
	runTextCases(t, New(), []textCase{
		{"data URL", `<img src="data:image/png;base64,` + png + `">`, `<img src="data:image/png;base64,` + imagePlaceholder + `">`},
		{"ACP image 内容块", `{"type":"image","mimeType":"image/png","data":"` + png + `"}`,
			`{"type":"image","mimeType":"image/png","data":"` + imagePlaceholder + `"}`},
		{"小 JPEG", `"data":"/9j/4AAQSkZJRgABAQAAAQABAAD"`, `"data":"` + imagePlaceholder + `"`},
		{"GIF", "R0lGODlhAQABAIAAAP///wAAACH5BAEAAAAALAAAAAABAAEAAAICRAEAOw==", imagePlaceholder},
		{"其他长 base64", "blob=" + strings.Repeat("QUJD", 75) + " end", "blob=" + base64Placeholder + " end"},
		{"短字符串不受影响", "sha256=0123456789abcdef", "sha256=0123456789abcdef"},
	})
}

// 覆盖：需求 20.2（检查点 6 提到的 AWS ARN、账号 ID 与邮箱）
func TestTextARNAccountEmail(t *testing.T) {
	runTextCases(t, New(), []textCase{
		{"profile ARN", "profileArn: arn:aws:codewhisperer:us-east-1:123456789012:profile/ABCDEFGHIJKL.",
			"profileArn: " + arnPlaceholder + "."},
		{"STS ARN", "User: arn:aws:sts::123456789012:assumed-role/Admin/alice is not authorized",
			"User: " + arnPlaceholder + " is not authorized"},
		{"其他分区", "arn:aws-cn:iam::123456789012:root", arnPlaceholder},
		{"账号 ID", "Account 123456789012 has no Kiro profile", "Account " + accountPlaceholder + " has no Kiro profile"},
		{"13 位时间戳", "elapsed=1795956084946", "elapsed=1795956084946"},
		{"UUID 的最后一段", "sess_00000001-0000-4000-8000-000000000001", "sess_00000001-0000-4000-8000-000000000001"},
		{"与字母相连", "id 123456789012abc", "id 123456789012abc"},
		{"邮箱", "已登录为 alice@example.com。", "已登录为 " + emailPlaceholder + "。"},
		{"含加号的邮箱", "<alice+kiro@corp.example.org>", "<" + emailPlaceholder + ">"},
		{"版本号不是邮箱", "kiro-cli@3.7.0", "kiro-cli@3.7.0"},
	})
}

// 覆盖：需求 20.2、20.4（不含隐私的诊断文本与 Kiro 错误原样保留）
func TestTextKeepsOrdinaryText(t *testing.T) {
	runTextCases(t, New(`C:\Users\alice`), []textCase{
		{"空串", "", ""},
		{"提权警告", "Warning: Kiro CLI is running as Administrator. Tools and commands have elevated access to files and system settings. Restart in a terminal without administrator privileges unless elevated access is intentional.",
			"Warning: Kiro CLI is running as Administrator. Tools and commands have elevated access to files and system settings. Restart in a terminal without administrator privileges unless elevated access is intentional."},
		{"额度错误", "You've reached your monthly usage limit. Please return next month to continue building. (Request ID: 3f1c2d4e-0000-4000-8000-000000000000)",
			"You've reached your monthly usage limit. Please return next month to continue building. (Request ID: 3f1c2d4e-0000-4000-8000-000000000000)"},
		{"会话占用", "This session is loaded in another program, prism-plugin-kiro (pid 4242), which owns its execution.",
			"This session is loaded in another program, prism-plugin-kiro (pid 4242), which owns its execution."},
		{"中文诊断", "未找到 Kiro CLI。请按 https://kiro.dev/docs/cli/installation/ 安装，或设置环境变量 PRISM_KIRO_CLI=<kiro-cli 的完整路径>",
			"未找到 Kiro CLI。请按 https://kiro.dev/docs/cli/installation/ 安装，或设置环境变量 PRISM_KIRO_CLI=<kiro-cli 的完整路径>"},
		{"多行文本保留换行", "第一行\n第二行", "第一行\n第二行"},
	})
}

// 覆盖：需求 20.3、20.4（无法作为家目录的路径被忽略）
func TestNewIgnoresUnusableHomes(t *testing.T) {
	for _, h := range []string{"", "  ", "/", `C:\`, "C:", "relative/dir", `\\server`} {
		if r := New(h); len(r.homes) != 0 {
			t.Errorf("New(%q) 不应产生家目录规则，得到 %d 条", h, len(r.homes))
		}
	}
	if r := New(`C:\Users\alice`, `c:/users/alice/`); len(r.homes) != 1 {
		t.Errorf("同一家目录的不同写法应合并为一条规则，得到 %d 条", len(r.homes))
	}
}

// 覆盖：需求 20.3、20.4（默认取 os.UserHomeDir；nil *Redactor 等同于 Default()）
func TestDefaultUsesUserHomeDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || homePattern(home) == nil {
		t.Skip("当前环境没有可用的家目录")
	}
	in := filepath.Join(home, ".kiro", "logs")
	want := "~" + string(filepath.Separator) + ".kiro" + string(filepath.Separator) + "logs"
	if got := Text(in); got != want {
		t.Fatalf("Text(<家目录>/.kiro/logs) = %q，期望 %q", got, want)
	}
	var nilRedactor *Redactor
	if got := nilRedactor.Text(in); got != want {
		t.Fatalf("nil Redactor 的 Text = %q，期望 %q", got, want)
	}
}

// 覆盖：需求 20.3（截断边界：按 rune 计数，结果不超过 2000 个字符且是合法 UTF-8）
func TestStderrLineTruncation(t *testing.T) {
	r := New()
	markerLen := utf8.RuneCountInString(truncMarker)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"恰好 2000 个字符", strings.Repeat("中", MaxStderrLineRunes), strings.Repeat("中", MaxStderrLineRunes)},
		{"2001 个字符", strings.Repeat("中", MaxStderrLineRunes+1), strings.Repeat("中", MaxStderrLineRunes-markerLen) + truncMarker},
		{"多字节与单字节混合", strings.Repeat("中", MaxStderrLineRunes-1) + "ab", strings.Repeat("中", MaxStderrLineRunes-markerLen) + truncMarker},
		{"远超上限", strings.Repeat("日志 ", 5000), string([]rune(strings.Repeat("日志 ", 5000))[:MaxStderrLineRunes-markerLen]) + truncMarker},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := r.StderrLine(c.in)
			if n := utf8.RuneCountInString(got); n > MaxStderrLineRunes {
				t.Fatalf("结果有 %d 个字符，超过 %d", n, MaxStderrLineRunes)
			}
			if !utf8.ValidString(got) {
				t.Fatal("结果不是合法的 UTF-8")
			}
			if got != c.want {
				t.Fatalf("结果与期望不同：前 20 个字符 %q，末尾 %q", firstRunes(got, 20), lastRunes(got, 20))
			}
		})
	}
}

// 覆盖：需求 20.3（先脱敏再截断：脱敏后变短的行不截断，截断点上的令牌不会残留片段）
func TestStderrLineRedactsBeforeTruncating(t *testing.T) {
	r := New(`C:\Users\alice`)
	in := strings.Repeat(`C:\Users\alice\x `, 150) // 2550 个字符，脱敏后 600 个
	if got, want := r.StderrLine(in), strings.Repeat(`~\x `, 150); got != want {
		t.Fatalf("脱敏后不应截断：得到 %d 个字符，末尾 %q", utf8.RuneCountInString(got), lastRunes(got, 20))
	}
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJlLXZhbHVlLTEyMw"
	prefix := strings.Repeat("中", 1990) + " "
	got := r.StderrLine(prefix + jwt)
	if got != prefix+tokenPlaceholder {
		t.Fatalf("截断点上的令牌应被整体删除，末尾为 %q", lastRunes(got, 20))
	}
	if strings.Contains(got, "eyJ") {
		t.Fatal("结果中残留令牌片段")
	}
}

// 覆盖：需求 20.3（转写结果是单行：去掉行尾换行、删除终端转义序列、控制字符换成空格、修复无效 UTF-8）
func TestStderrLineSingleLine(t *testing.T) {
	r := New(`C:\Users\alice`)
	cases := []textCase{
		{"行尾 CRLF", "Warning: x\r\n", "Warning: x"},
		{"内嵌换行", "第一行\n第二行\r第三行", "第一行 第二行 第三行"},
		{"制表符", "a\tb", "a b"},
		{"Unicode 行分隔符", "a\u2028b", "a b"},
		{"颜色", "\x1b[33mWarning\x1b[0m: x", "Warning: x"},
		{"转义序列切开的路径", "C:\\Users\\\x1b[1malice\x1b[0m\\x", `~\x`},
		{"超链接中的授权 URL", "\x1b]8;;https://x.example/authorize?state=abc\x1b\\点击\x1b]8;;\x1b\\", "点击"},
		{"无效 UTF-8", "abc\xff\xfe def", "abc\uFFFD def"},
		{"提权警告原样保留", "Hide this warning: kiro-cli settings app.warnOnElevatedPrivileges false", "Hide this warning: kiro-cli settings app.warnOnElevatedPrivileges false"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := r.StderrLine(c.in); got != c.want {
				t.Fatalf("StderrLine(%q) = %q，期望 %q", c.in, got, c.want)
			}
		})
	}
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

func lastRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[len(r)-n:]
	}
	return string(r)
}
