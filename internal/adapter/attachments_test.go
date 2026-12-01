package adapter

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// 附件测试的本地文件都放在 t.TempDir() 下名为 attachmentTestDirName 的子目录里，文件名以 attachmentTestFilePrefix
// 开头，且与附件名不同。断言错误文本与元数据中没有这两个标记，就能确认没有带出本地路径：即使路径中的家目录被
// redact.Text 换成 ~，目录名与文件名仍会留下。图片内容都是合成数据，不检查文件头。

const (
	attachmentTestDirName    = "attachment-secret-dir"
	attachmentTestFilePrefix = "attachment-local-"
)

var (
	attachmentTestPNG  = []byte("\x89PNG\r\n\x1a\n合成的 PNG 数据")
	attachmentTestJPEG = []byte("\xff\xd8\xff\xe0合成的 JPEG 数据")
)

// attachmentTestDir 创建并返回本测试的附件目录。
func attachmentTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), attachmentTestDirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("创建附件目录失败：%v", err)
	}
	return dir
}

// attachmentTestFile 在 dir 中写入名为 attachmentTestFilePrefix+file 的文件，返回它的路径。
func attachmentTestFile(t *testing.T, dir, file string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, attachmentTestFilePrefix+file)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("写入 %s 失败：%v", file, err)
	}
	return p
}

// attachmentTestSized 在 dir 中创建名为 attachmentTestFilePrefix+file、大小为 size 字节（内容全为 0）的文件，
// 返回它的路径。
func attachmentTestSized(t *testing.T, dir, file string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, attachmentTestFilePrefix+file)
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("创建 %s 失败：%v", file, err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatalf("设置 %s 的大小失败：%v", file, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("关闭 %s 失败：%v", file, err)
	}
	return p
}

// attachmentTestMissing 返回 dir 中一个不存在的文件的路径。
func attachmentTestMissing(dir, file string) string {
	return filepath.Join(dir, attachmentTestFilePrefix+file)
}

// attachmentTestNoLocalPath 断言 s 中没有本地路径的痕迹：测试目录名与本地文件名前缀。
func attachmentTestNoLocalPath(t *testing.T, s string) {
	t.Helper()
	for _, mark := range []string{attachmentTestDirName, attachmentTestFilePrefix} {
		if strings.Contains(s, mark) {
			t.Errorf("文本不应带出本地路径（含 %q）：%s", mark, s)
		}
	}
}

// attachmentTestRejected 断言 err 是原因为 problem、附件名为 name 的 *attachmentError，错误文本包含 want 中的每一项，
// 且没有本地路径的痕迹；MIME 类型以外的错误文本不含任何路径分隔符。
func attachmentTestRejected(t *testing.T, err error, problem attachmentProblem, name string, want ...string) {
	t.Helper()
	var ae *attachmentError
	if !errors.As(err, &ae) {
		t.Fatalf("错误应为 *attachmentError，实际为 %T：%v", err, err)
	}
	if ae.Problem != problem || ae.Name != name {
		t.Errorf("Problem、Name = %q、%q，期望 %q、%q", ae.Problem, ae.Name, problem, name)
	}
	msg := err.Error()
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("错误文本应包含 %q：%s", w, msg)
		}
	}
	attachmentTestNoLocalPath(t, msg)
	if problem != attachmentProblemMIME && strings.ContainsAny(msg, `/\`) {
		t.Errorf("错误文本不应含路径分隔符：%s", msg)
	}
}

// 覆盖：需求 11.1（合格图片编码为 base64，作为带 mimeType 的 ACP image 内容块，依次排在文本之后）、
// 需求 11.2（只有图片、没有文本的消息；只有空白的文本被省略）
func TestAttachmentPromptBuildsBlocks(t *testing.T) {
	dir := attachmentTestDir(t)
	atts := []pluginbridge.Attachment{
		{Name: "photo.png", MIMEType: "image/png", LocalPath: attachmentTestFile(t, dir, "0.png", attachmentTestPNG)},
		{Name: "shot.jpg", MIMEType: "image/jpeg", LocalPath: attachmentTestFile(t, dir, "1.jpg", attachmentTestJPEG)},
	}
	images := []kiro.ContentBlock{
		kiro.ImageBlock("image/png", base64.StdEncoding.EncodeToString(attachmentTestPNG)),
		kiro.ImageBlock("image/jpeg", base64.StdEncoding.EncodeToString(attachmentTestJPEG)),
	}
	withText := func(text string) []kiro.ContentBlock {
		return append([]kiro.ContentBlock{kiro.TextBlock(text)}, images...)
	}
	cases := []struct {
		name string
		text string
		want []kiro.ContentBlock
	}{
		{"文本在前、图片依次在后", "请看这两张图", withText("请看这两张图")},
		{"文本原样保留", "  请看图\n", withText("  请看图\n")},
		{"只有图片、没有文本", "", images},
		{"只有空白的文本被省略", " \r\n\t", images},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := attachmentPrompt(c.text, atts, true)
			if err != nil {
				t.Fatalf("attachmentPrompt 失败：%v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("内容块 = %+v，期望 %+v", got, c.want)
			}
		})
	}

	t.Run("线上形状", func(t *testing.T) {
		got, err := attachmentPrompt("看图", atts[:1], true)
		if err != nil {
			t.Fatalf("attachmentPrompt 失败：%v", err)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("编码内容块失败：%v", err)
		}
		want := `[{"type":"text","text":"看图"},{"type":"image","mimeType":"image/png","data":"` +
			base64.StdEncoding.EncodeToString(attachmentTestPNG) + `"}]`
		if string(raw) != want {
			t.Fatalf("内容块的 JSON = %s，期望 %s", raw, want)
		}
	})

	t.Run("没有附件时不看图片能力", func(t *testing.T) {
		got, err := attachmentPrompt("你好", nil, false)
		if err != nil {
			t.Fatalf("attachmentPrompt 失败：%v", err)
		}
		if want := []kiro.ContentBlock{kiro.TextBlock("你好")}; !reflect.DeepEqual(got, want) {
			t.Fatalf("内容块 = %+v，期望 %+v", got, want)
		}
	})
}

// 覆盖：需求 11.3（只接受 image/png、image/jpeg、image/gif 与 image/webp，不区分大小写；非标准的 image/jpg 当作
// image/jpeg 接受，内容块的 mimeType 写成 image/jpeg；其他类型在读取任何本地文件之前拒绝整条消息，错误指出附件名与
// MIME 类型，列出的允许类型只有标准写法）
func TestAttachmentMIMEWhitelist(t *testing.T) {
	if want := []string{"image/png", "image/jpeg", "image/gif", "image/webp"}; !reflect.DeepEqual(attachmentMIMETypes, want) {
		t.Fatalf("白名单 = %v，期望 %v", attachmentMIMETypes, want)
	}
	for _, mt := range attachmentMIMETypes {
		if !strings.Contains(attachmentAllowedText, mt) {
			t.Errorf("白名单的写法 %q 缺少 %s", attachmentAllowedText, mt)
		}
	}
	if strings.Contains(attachmentAllowedText, "image/jpg") {
		t.Errorf("错误文本中的允许类型只写标准写法，不应出现别名 image/jpg：%q", attachmentAllowedText)
	}

	dir := attachmentTestDir(t)
	path := attachmentTestFile(t, dir, "image", attachmentTestPNG)
	accepted := []struct{ name, raw, want string }{
		{"png", "image/png", "image/png"},
		{"jpeg", "image/jpeg", "image/jpeg"},
		{"gif", "image/gif", "image/gif"},
		{"webp", "image/webp", "image/webp"},
		{"全大写", "IMAGE/PNG", "image/png"},
		{"大小写混合", "Image/Jpeg", "image/jpeg"},
		{"首尾空白", " image/GIF\t", "image/gif"},
		{"带参数", "image/WebP; charset=binary", "image/webp"},
		{"参数写错", "image/png; charset", "image/png"},
		{"jpg 别名", "image/jpg", "image/jpeg"},
		{"大写的 jpg 别名", "IMAGE/JPG", "image/jpeg"},
		{"带参数的 jpg 别名", " image/jpg; q=1 ", "image/jpeg"},
	}
	for _, c := range accepted {
		t.Run("接受"+c.name, func(t *testing.T) {
			blocks, err := attachmentPrompt("", []pluginbridge.Attachment{{Name: "a", MIMEType: c.raw, LocalPath: path}}, true)
			if err != nil {
				t.Fatalf("MIME 类型 %q 应被接受：%v", c.raw, err)
			}
			if len(blocks) != 1 || blocks[0].Type != kiro.ContentTypeImage || blocks[0].MimeType != c.want {
				t.Fatalf("内容块 = %+v，期望 mimeType 为 %s 的 image", blocks, c.want)
			}
		})
	}

	// 本地文件不存在：MIME 类型先于本地文件检查，错误仍是 MIME 类型不受支持。
	missing := attachmentTestMissing(dir, "report")
	rejected := []struct{ name, raw, shown string }{
		{"pjpeg", "image/pjpeg", "MIME 类型 image/pjpeg 不受支持"},
		{"svg", "image/svg+xml", "MIME 类型 image/svg+xml 不受支持"},
		{"大写的 heic", "IMAGE/HEIC", "MIME 类型 image/heic 不受支持"},
		{"bmp", "image/bmp", "MIME 类型 image/bmp 不受支持"},
		{"pdf", "application/pdf", "MIME 类型 application/pdf 不受支持"},
		{"带参数的文本", "text/plain; charset=utf-8", "MIME 类型 text/plain 不受支持"},
		{"通用二进制", "application/octet-stream", "MIME 类型 application/octet-stream 不受支持"},
		{"缺少子类型", "image", "MIME 类型 image 不受支持"},
		{"无法解析", "image/png/x", "MIME 类型 image/png/x 不受支持"},
		{"空", "", "没有声明 MIME 类型"},
		{"只有空白", "  ", "没有声明 MIME 类型"},
	}
	for _, c := range rejected {
		t.Run("拒绝"+c.name, func(t *testing.T) {
			atts := []pluginbridge.Attachment{{Name: "report.pdf", MIMEType: c.raw, LocalPath: missing}}
			blocks, err := attachmentPrompt("看看这个", atts, true)
			if blocks != nil {
				t.Fatalf("整条消息应被拒绝，却得到内容块 %+v", blocks)
			}
			attachmentTestRejected(t, err, attachmentProblemMIME, "report.pdf", "附件“report.pdf”", c.shown, attachmentAllowedText)
		})
	}
}

// 覆盖：需求 11.4（单个附件恰好 20 MiB 时通过，多 1 字节即拒绝整条消息，错误指出附件名与大小上限）
func TestAttachmentSizeLimit(t *testing.T) {
	if attachmentMaxBytes != 20*1024*1024 {
		t.Fatalf("attachmentMaxBytes = %d，期望 20 MiB", attachmentMaxBytes)
	}
	dir := attachmentTestDir(t)

	exact := pluginbridge.Attachment{Name: "exact.png", MIMEType: "image/png", LocalPath: attachmentTestSized(t, dir, "exact.png", attachmentMaxBytes)}
	blocks, err := attachmentPrompt("", []pluginbridge.Attachment{exact}, true)
	if err != nil {
		t.Fatalf("恰好 20 MiB 的附件应被接受：%v", err)
	}
	if len(blocks) != 1 || len(blocks[0].Data) != base64.StdEncoding.EncodedLen(int(attachmentMaxBytes)) {
		t.Fatalf("应得到一个含 20 MiB 数据的 image 内容块，实际 %d 个", len(blocks))
	}
	decoded, err := base64.StdEncoding.DecodeString(blocks[0].Data)
	if err != nil || int64(len(decoded)) != attachmentMaxBytes {
		t.Fatalf("base64 数据解码后为 %d 字节（%v），期望 %d", len(decoded), err, attachmentMaxBytes)
	}

	over := pluginbridge.Attachment{Name: "over.png", MIMEType: "image/png", LocalPath: attachmentTestSized(t, dir, "over.png", attachmentMaxBytes+1)}
	blocks, err = attachmentPrompt("看图", []pluginbridge.Attachment{over}, true)
	if blocks != nil {
		t.Fatalf("超过上限的消息应被拒绝，却得到 %d 个内容块", len(blocks))
	}
	attachmentTestRejected(t, err, attachmentProblemTooLarge, "over.png", "附件“over.png”", "20 MiB")
}

// 覆盖：需求 11.5（本地文件不存在、不可读或不是普通文件时拒绝整条消息，错误指出附件名、不含本地路径）
func TestAttachmentLocalFileProblems(t *testing.T) {
	dir := attachmentTestDir(t)
	cases := []struct {
		name    string
		path    string
		problem attachmentProblem
		want    string
	}{
		{"文件不存在", attachmentTestMissing(dir, "gone.png"), attachmentProblemMissing, "不存在"},
		{"所在目录不存在", filepath.Join(attachmentTestMissing(dir, "nodir"), "a.png"), attachmentProblemMissing, "不存在"},
		{"LocalPath 为空", "", attachmentProblemMissing, "不存在"},
		{"LocalPath 只有空白", "  ", attachmentProblemMissing, "不存在"},
		{"LocalPath 是目录", dir, attachmentProblemUnreadable, "无法读取"},
		{"空文件", attachmentTestFile(t, dir, "empty.png", nil), attachmentProblemEmptyFile, "空文件"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			atts := []pluginbridge.Attachment{{Name: "photo.png", MIMEType: "image/png", LocalPath: c.path}}
			blocks, err := attachmentPrompt("看图", atts, true)
			if blocks != nil {
				t.Fatalf("整条消息应被拒绝，却得到内容块 %+v", blocks)
			}
			attachmentTestRejected(t, err, c.problem, "photo.png", "附件“photo.png”", c.want)
		})
	}

	t.Run("没有读权限", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows 上 os.Chmod 只能设置只读属性，无法禁止读取")
		}
		p := attachmentTestFile(t, dir, "locked.png", attachmentTestPNG)
		if err := os.Chmod(p, 0); err != nil {
			t.Fatalf("去掉读权限失败：%v", err)
		}
		if f, err := os.Open(p); err == nil {
			f.Close()
			t.Skip("当前用户（例如 root）不受权限位限制，无法构造不可读的文件")
		}
		_, err := attachmentPrompt("", []pluginbridge.Attachment{{Name: "locked.png", MIMEType: "image/png", LocalPath: p}}, true)
		attachmentTestRejected(t, err, attachmentProblemUnreadable, "locked.png", "附件“locked.png”", "无法读取")
	})
}

// 覆盖：需求 11.6（Initialize_Result 未声明图片 prompt 能力时拒绝含图片的消息；能力检查在 MIME 类型之后、读取本地
// 文件之前；不含图片的消息不受影响）
func TestAttachmentImagePromptCapability(t *testing.T) {
	dir := attachmentTestDir(t)
	photo := pluginbridge.Attachment{Name: "photo.png", MIMEType: "image/png", LocalPath: attachmentTestFile(t, dir, "photo.png", attachmentTestPNG)}

	// 能力取自 Initialize_Result：promptCapabilities.image 缺省即未声明。
	var undeclared kiro.InitializeResult
	if err := json.Unmarshal([]byte(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"promptCapabilities":{"embeddedContext":true}}}`), &undeclared); err != nil {
		t.Fatalf("解码 Initialize_Result 失败：%v", err)
	}
	for _, text := range []string{"请看图", ""} {
		blocks, err := attachmentPrompt(text, []pluginbridge.Attachment{photo}, undeclared.SupportsImagePrompt())
		if blocks != nil {
			t.Fatalf("文本 %q：整条消息应被拒绝，却得到内容块 %+v", text, blocks)
		}
		attachmentTestRejected(t, err, attachmentProblemNoImagePrompt, "", "图片", "promptCapabilities.image")
	}

	gone := pluginbridge.Attachment{Name: "gone.png", MIMEType: "image/png", LocalPath: attachmentTestMissing(dir, "gone.png")}
	_, err := attachmentPrompt("", []pluginbridge.Attachment{gone}, false)
	attachmentTestRejected(t, err, attachmentProblemNoImagePrompt, "", "promptCapabilities.image")

	pdf := pluginbridge.Attachment{Name: "a.pdf", MIMEType: "application/pdf", LocalPath: photo.LocalPath}
	_, err = attachmentPrompt("", []pluginbridge.Attachment{photo, pdf}, false)
	attachmentTestRejected(t, err, attachmentProblemMIME, "a.pdf", "附件“a.pdf”", "application/pdf")

	blocks, err := attachmentPrompt("只有文本", nil, undeclared.SupportsImagePrompt())
	if err != nil || !reflect.DeepEqual(blocks, []kiro.ContentBlock{kiro.TextBlock("只有文本")}) {
		t.Fatalf("只有文本的消息不受图片能力影响：%+v，%v", blocks, err)
	}

	declared := kiro.InitializeResult{AgentCapabilities: kiro.AgentCapabilities{PromptCapabilities: kiro.PromptCapabilities{Image: true}}}
	if blocks, err := attachmentPrompt("", []pluginbridge.Attachment{photo}, declared.SupportsImagePrompt()); err != nil || len(blocks) != 1 {
		t.Fatalf("声明了图片能力时应接受图片：%+v，%v", blocks, err)
	}
}

// 覆盖：需求 11.3、11.4、11.5（多个附件中任一不合格时整条消息被拒绝，不返回任何内容块，错误只指出不合格的附件）
func TestAttachmentRejectsWholeMessage(t *testing.T) {
	dir := attachmentTestDir(t)
	first := pluginbridge.Attachment{Name: "first.png", MIMEType: "image/png", LocalPath: attachmentTestFile(t, dir, "first.png", attachmentTestPNG)}
	last := pluginbridge.Attachment{Name: "last.jpg", MIMEType: "image/jpeg", LocalPath: attachmentTestFile(t, dir, "last.jpg", attachmentTestJPEG)}
	cases := []struct {
		name    string
		bad     pluginbridge.Attachment
		problem attachmentProblem
	}{
		{"MIME 类型不受支持", pluginbridge.Attachment{Name: "bad.bmp", MIMEType: "image/bmp", LocalPath: first.LocalPath}, attachmentProblemMIME},
		{"超过大小上限", pluginbridge.Attachment{Name: "bad.png", MIMEType: "image/png", LocalPath: attachmentTestSized(t, dir, "big.png", attachmentMaxBytes+1)}, attachmentProblemTooLarge},
		{"本地文件不存在", pluginbridge.Attachment{Name: "bad.gif", MIMEType: "image/gif", LocalPath: attachmentTestMissing(dir, "gone.gif")}, attachmentProblemMissing},
		{"空文件", pluginbridge.Attachment{Name: "bad.webp", MIMEType: "image/webp", LocalPath: attachmentTestFile(t, dir, "empty.webp", nil)}, attachmentProblemEmptyFile},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocks, err := attachmentPrompt("三张图", []pluginbridge.Attachment{first, c.bad, last}, true)
			if blocks != nil {
				t.Fatalf("整条消息应被拒绝，却得到 %d 个内容块", len(blocks))
			}
			attachmentTestRejected(t, err, c.problem, c.bad.Name, "附件“"+c.bad.Name+"”")
			if msg := err.Error(); strings.Contains(msg, first.Name) || strings.Contains(msg, last.Name) {
				t.Errorf("错误只应指出不合格的附件：%s", msg)
			}
		})
	}
}

// 覆盖：需求 11.5（错误文本只用附件名指代附件：附件名带路径时只保留文件名，没有附件名时用序号指代，从不带出
// LocalPath 与系统错误）
func TestAttachmentErrorNaming(t *testing.T) {
	dir := attachmentTestDir(t)
	good := pluginbridge.Attachment{Name: "good.png", MIMEType: "image/png", LocalPath: attachmentTestFile(t, dir, "good.png", attachmentTestPNG)}
	cases := []struct {
		name, attName, wantName, wantSubject string
	}{
		{"普通文件名", "photo.png", "photo.png", "附件“photo.png”"},
		{"去掉首尾空白", " photo.png\n", "photo.png", "附件“photo.png”"},
		{"附件名是 Windows 路径", `C:\Users\someone\private-dir\photo.png`, "photo.png", "附件“photo.png”"},
		{"附件名是 Unix 路径", "/home/someone/private-dir/photo.png", "photo.png", "附件“photo.png”"},
		{"附件名是本地路径", attachmentTestMissing(dir, "photo.png"), attachmentTestFilePrefix + "photo.png", ""},
		{"没有附件名", "", "", "第 2 个附件"},
		{"附件名只有目录", `private-dir\`, "", "第 2 个附件"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad := pluginbridge.Attachment{Name: c.attName, MIMEType: "image/png", LocalPath: attachmentTestMissing(dir, "gone.png")}
			_, err := attachmentPrompt("", []pluginbridge.Attachment{good, bad}, true)
			var ae *attachmentError
			if !errors.As(err, &ae) || ae.Problem != attachmentProblemMissing || ae.Name != c.wantName {
				t.Fatalf("错误 = %#v，期望附件名为 %q 的 missing 错误", err, c.wantName)
			}
			msg := err.Error()
			if c.wantSubject != "" && !strings.Contains(msg, c.wantSubject) {
				t.Errorf("错误文本应包含 %q：%s", c.wantSubject, msg)
			}
			for _, mark := range []string{attachmentTestDirName, "someone", "private-dir", "Users", "home", `\`, "/"} {
				if strings.Contains(msg, mark) {
					t.Errorf("错误文本不应包含 %q：%s", mark, msg)
				}
			}
		})
	}
}

// 覆盖：需求 10.10（既没有文本也没有附件的消息返回参数错误；只有空白的文本算没有文本）、需求 11.2（只有附件的
// 消息不算空消息）
func TestAttachmentMessageEmpty(t *testing.T) {
	one := []pluginbridge.Attachment{{Name: "a.png", MIMEType: "image/png", LocalPath: "unused"}}
	cases := []struct {
		name string
		text string
		atts []pluginbridge.Attachment
		want bool
	}{
		{"没有文本也没有附件", "", nil, true},
		{"只有空白的文本", " \r\n\t", nil, true},
		{"空的附件列表", "", []pluginbridge.Attachment{}, true},
		{"有文本", "你好", nil, false},
		{"只有附件", "", one, false},
		{"空白文本加附件", "  ", one, false},
	}
	for _, c := range cases {
		if got := attachmentMessageEmpty(c.text, c.atts); got != c.want {
			t.Errorf("%s：attachmentMessageEmpty = %v，期望 %v", c.name, got, c.want)
		}
	}
	for _, text := range []string{"", " \n"} {
		blocks, err := attachmentPrompt(text, nil, true)
		if blocks != nil || !errors.Is(err, attachmentErrEmptyMessage) {
			t.Fatalf("文本 %q：应返回 attachmentErrEmptyMessage，实际 %+v，%v", text, blocks, err)
		}
		attachmentTestRejected(t, err, attachmentProblemEmptyMessage, "", "既没有文本也没有附件")
	}
}

// 覆盖：需求 11.7（事件与历史中的图片只有 name、mime_type 与 kind=image，不含本地路径、URI 或 base64 数据；Kiro 与
// Hub 都没有提供名称时由插件生成“图片 N”）
func TestAttachmentMetadata(t *testing.T) {
	dir := attachmentTestDir(t)
	p := attachmentTestFile(t, dir, "photo.png", attachmentTestPNG)

	t.Run("消息附件", func(t *testing.T) {
		atts := []pluginbridge.Attachment{
			{Name: "photo.png", MIMEType: "IMAGE/PNG", LocalPath: p},
			{Name: "", MIMEType: "image/jpeg", LocalPath: p},
			{Name: `C:\Users\someone\private-dir\shot.webp`, MIMEType: "image/webp; x=1", LocalPath: p},
			{Name: "glasses.jpg", MIMEType: "image/jpg", LocalPath: p}, // 非标准写法，按 image/jpeg 描述
		}
		want := []map[string]any{
			{"name": "photo.png", "mime_type": "image/png", "kind": "image"},
			{"name": "图片 2", "mime_type": "image/jpeg", "kind": "image"},
			{"name": "shot.webp", "mime_type": "image/webp", "kind": "image"},
			{"name": "glasses.jpg", "mime_type": "image/jpeg", "kind": "image"},
		}
		got := attachmentMetadata(atts)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("元数据 = %v，期望 %v", got, want)
		}
		blocks, err := attachmentPrompt("看图", atts, true)
		if err != nil {
			t.Fatalf("attachmentPrompt 失败：%v", err)
		}
		raw, err := json.Marshal(map[string]any{attachmentMetadataKey: got})
		if err != nil {
			t.Fatalf("编码元数据失败：%v", err)
		}
		attachmentTestNoLocalPath(t, string(raw))
		for _, mark := range []string{blocks[1].Data, "someone", "private-dir", `\\`, "data", "local_path", "uri"} {
			if strings.Contains(string(raw), mark) {
				t.Errorf("元数据不应包含 %q：%s", mark, raw)
			}
		}
		if got := attachmentMetadata(nil); got != nil {
			t.Errorf("没有附件时应返回 nil，实际 %v", got)
		}
	})

	t.Run("回放与历史中的图片内容块", func(t *testing.T) {
		data := base64.StdEncoding.EncodeToString(attachmentTestPNG)
		blocks := []kiro.ContentBlock{
			kiro.TextBlock("请看图"),
			kiro.ImageBlock("image/png", data),
			{Type: kiro.ContentTypeImage, MimeType: "Image/JPEG", Data: data, URI: "file:///home/someone/private-dir/a.jpg"},
			{Type: kiro.ContentTypeImage, MimeType: "image/gif"}, // SessionManager 已删去数据
		}
		want := []map[string]any{
			{"name": "图片 1", "mime_type": "image/png", "kind": "image"},
			{"name": "图片 2", "mime_type": "image/jpeg", "kind": "image"},
			{"name": "图片 3", "mime_type": "image/gif", "kind": "image"},
		}
		got := attachmentBlockMetadata(blocks)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("元数据 = %v，期望 %v", got, want)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("编码元数据失败：%v", err)
		}
		for _, mark := range []string{data, "file:", "someone", "private-dir", "data", "uri"} {
			if strings.Contains(string(raw), mark) {
				t.Errorf("元数据不应包含 %q：%s", mark, raw)
			}
		}
		if got := attachmentBlockMetadata([]kiro.ContentBlock{kiro.TextBlock("只有文本")}); got != nil {
			t.Errorf("没有图片时应返回 nil，实际 %v", got)
		}
	})
}
