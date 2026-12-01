package adapter

// Feature: prism-plugin-kiro, Property 19: 非法消息发送前拒绝且零 ACP 调用
// 覆盖：需求 10.10、11.3、11.4、11.5、11.6
//
// 随机生成不合格的消息：既无文本也无附件（文本为空白）、MIME 类型不受支持、超过 20 MiB、本地文件不存在或 LocalPath 为空、
// 本地路径是目录或空文件、Initialize_Result 未声明图片 prompt 能力时含图片；合格的附件与文本随机混入同一条消息。
// send 必须在发出任何 ACP 请求之前拒绝整条消息，返回中文错误：附件类错误含附件名（附件名中的目录部分与本地路径不外泄），
// 过大时指出 20 MiB 上限，MIME 不受支持时指出 MIME 类型。唯一的例外是 Kiro CLI 尚未启动时为得知图片 prompt 能力而发的
// initialize（只有“未声明图片 prompt 能力”这一类）；此外不读取会话列表、不加载会话、不发 prompt，也没有 Active_Turn。

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// 不合格消息的种类。
const (
	propBRejectEmpty      = iota // 既无文本也无附件
	propBRejectMIME              // MIME 类型不受支持
	propBRejectTooLarge          // 超过 20 MiB
	propBRejectMissing           // 本地文件不存在
	propBRejectNoPath            // LocalPath 为空
	propBRejectDirectory         // 本地路径是目录
	propBRejectEmptyFile         // 本地文件为空
	propBRejectNoImageCap        // 未声明图片 prompt 能力
	propBRejectKinds
)

const propBPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="

type propBRejectCase struct {
	Kind    int
	Text    string   // 消息文本；空消息时为空白
	Name    string   // 不合格附件的名称（可含目录、可为空）
	MIME    string   // 不受支持的 MIME 类型
	Before  []string // 不合格附件之前的合格附件的 MIME 类型
	After   []string // 之后的
	Started bool     // 发送之前 Kiro CLI 是否已启动
}

type propBRejectFiles struct {
	png, big, empty, dir, missing string
}

func propBGenReject(r *rand.Rand) propBRejectCase {
	goodMIME := []string{"image/png", "image/jpeg", "image/gif", "image/webp", "Image/PNG", "image/jpg", " image/webp "}
	badMIME := []string{"text/plain", "application/pdf", "image/svg+xml", "image/bmp", "video/mp4", "IMAGE/TIFF", "", "png"}
	names := []string{"照片.png", "a b.jpg", "图 1.webp", "IMG_0001.JPG", "", "  ",
		`C:\Users\小明\秘密\pic.png`, "/home/xiaoming/机密/pic.gif", "../上级目录/x.webp"}
	c := propBRejectCase{
		Kind:    r.Intn(propBRejectKinds),
		Text:    propBPick(r, []string{"", "  ", "\n\t", "你好", "看看这张图", " 带空白的文本 "}),
		Name:    propBPick(r, names),
		MIME:    propBPick(r, badMIME),
		Started: r.Intn(2) == 0,
	}
	for i, n := 0, r.Intn(3); i < n; i++ {
		c.Before = append(c.Before, propBPick(r, goodMIME))
	}
	for i, n := 0, r.Intn(3); i < n; i++ {
		c.After = append(c.After, propBPick(r, goodMIME))
	}
	if c.Kind == propBRejectEmpty {
		c.Text, c.Before, c.After = propBPick(r, []string{"", "  ", "\n\t"}), nil, nil
	}
	if c.Kind == propBRejectNoImageCap && len(c.Before)+len(c.After) == 0 {
		c.After = []string{"image/png"}
	}
	return c
}

func TestPropertyBInvalidMessageRejectedBeforeAnyACP(t *testing.T) {
	dir := t.TempDir()
	files := propBRejectFiles{
		png:     filepath.Join(dir, "good.png"),
		big:     filepath.Join(dir, "big.png"),
		empty:   filepath.Join(dir, "empty.png"),
		dir:     filepath.Join(dir, "目录"),
		missing: filepath.Join(dir, "gone.png"),
	}
	data, err := base64.StdEncoding.DecodeString(propBPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.png, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(files.big) // 稀疏的超限文件：只比上限多 1 字节，被拒绝时不会读取内容
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(attachmentMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	propBCheck(t, 1901, propBGenReject, func(t *testing.T, c propBRejectCase) error {
		sc := harnessSessionScenario("sess_pb19")
		if c.Kind == propBRejectNoImageCap {
			sc.Initialize.Image = fakeacp.Bool(false)
		}
		var opts []harnessOption
		if !c.Started {
			opts = append(opts, harnessNotStarted())
		}
		h := harnessNew(t, sc, opts...)

		good := func(mime string) pluginbridge.Attachment {
			return pluginbridge.Attachment{Name: "ok.png", MIMEType: mime, LocalPath: files.png}
		}
		bad := pluginbridge.Attachment{Name: c.Name, MIMEType: "image/png", LocalPath: files.png}
		switch c.Kind {
		case propBRejectMIME:
			bad.MIMEType = c.MIME
		case propBRejectTooLarge:
			bad.LocalPath = files.big
		case propBRejectMissing:
			bad.LocalPath = files.missing
		case propBRejectNoPath:
			bad.LocalPath = ""
		case propBRejectDirectory:
			bad.LocalPath = files.dir
		case propBRejectEmptyFile:
			bad.LocalPath = files.empty
		}
		var atts []pluginbridge.Attachment
		for _, m := range c.Before {
			atts = append(atts, good(m))
		}
		badIndex := len(atts)
		if c.Kind != propBRejectEmpty && c.Kind != propBRejectNoImageCap {
			atts = append(atts, bad)
		}
		for _, m := range c.After {
			atts = append(atts, good(m))
		}

		mark := h.mark()
		receipt, err := h.a.Send(h.reqCtx(), h.native("sess_pb19"), harnessMessage(c.Text, atts...))
		var attErr *attachmentError
		if !errors.As(err, &attErr) || receipt.Accepted {
			return fmt.Errorf("应返回附件或参数错误并拒绝整条消息，实际为 %+v、%v", receipt, err)
		}
		msg := err.Error()
		if !propBHasHan(msg) {
			return fmt.Errorf("错误应是中文说明：%q", msg)
		}
		for _, leak := range []string{dir, "good.png", "gone.png"} {
			if strings.Contains(msg, leak) {
				return fmt.Errorf("错误不应包含本地路径 %q：%q", leak, msg)
			}
		}
		switch c.Kind {
		case propBRejectEmpty, propBRejectNoImageCap:
		default:
			// 附件类错误指出附件名（只含名称本身，附件名中的目录部分不外泄），没有名称时指出是第几个附件。
			base := attachmentBaseName(c.Name)
			if base != "" && !strings.Contains(msg, base) {
				return fmt.Errorf("错误应指出附件名 %q：%q", base, msg)
			}
			if base == "" && !strings.Contains(msg, fmt.Sprintf("第 %d 个附件", badIndex+1)) {
				return fmt.Errorf("没有附件名时应指出是第 %d 个附件：%q", badIndex+1, msg)
			}
			if trimmed := strings.TrimSpace(c.Name); trimmed != base && strings.Contains(msg, strings.TrimSpace(trimmed[:len(trimmed)-len(base)])) {
				return fmt.Errorf("错误不应包含附件名中的目录部分：%q（名称 %q）", msg, c.Name)
			}
		}
		switch c.Kind {
		case propBRejectMIME:
			if mt := strings.ToLower(strings.TrimSpace(c.MIME)); mt != "" && !strings.Contains(msg, mt) {
				return fmt.Errorf("MIME 类型不受支持时错误应指出 %q：%q", mt, msg)
			}
		case propBRejectTooLarge:
			if !strings.Contains(msg, "20 MiB") {
				return fmt.Errorf("附件过大时错误应指出 20 MiB 上限：%q", msg)
			}
		}

		// 零 ACP 调用：只有 Kiro CLI 尚未启动、为得知图片 prompt 能力而发的 initialize 例外。
		var allowed []string
		if c.Kind == propBRejectNoImageCap && !c.Started {
			allowed = []string{kiro.MethodInitialize}
		}
		for _, r := range h.requestsSince(mark) {
			if r.Method != kiro.MethodInitialize || len(allowed) == 0 {
				return fmt.Errorf("不应向 Kiro CLI 发出任何请求，Fake 收到了 %s", r.Method)
			}
		}
		if _, ok := h.sm.ActiveTurn("sess_pb19"); ok {
			return errors.New("被拒绝的消息不应产生 Active_Turn")
		}
		return nil
	})
}

// propBHasHan 报告 s 是否含汉字。
func propBHasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
