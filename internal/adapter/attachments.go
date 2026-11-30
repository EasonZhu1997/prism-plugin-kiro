package adapter

// 本文件实现图片附件的校验、编码与元数据（需求 11；设计 Error Handling 的“参数错误”与 History Reading 的
// 组装规则；docs/CONTRACT.md 检查点 6 的决定 #18）。这里只有纯函数：读取本地文件，但不发任何 ACP 请求，
// 也不依赖 Adapter。
//
//   - Hub 把附件物化为本地文件，经 pluginbridge.Attachment（Name、MIMEType、LocalPath）传入，不内联数据。
//   - 只接受 image/png、image/jpeg、image/gif 与 image/webp（不区分大小写，忽略首尾空白与参数；非标准的 image/jpg
//     当作 image/jpeg，发给 Kiro 时写成 image/jpeg）；单个附件不超过 20 MiB；本地文件必须存在、可读、是普通文件且
//     不为空；含图片的消息还要求 Initialize_Result 声明了图片 prompt 能力。
//   - 任一附件不合格时整条消息被拒绝：attachmentPrompt 返回 *attachmentError，调用方（send 与新建会话）据此在
//     发出任何 ACP 请求之前返回。错误文本用附件名指代附件，指出 MIME 类型或大小上限，经 redact.Text 脱敏；
//     从不包含 LocalPath，也不带底层的系统错误（系统错误的文本含路径）。
//   - 合格的图片编码为 base64，作为带 mimeType 的 ACP image 内容块排在文本之后，实测形状为
//     {"type":"image","mimeType":"image/png","data":"<base64>"}；只有图片、没有文本的消息也合法。
//   - Plugin_Event 与 History_Stream 中的图片只用 name、mime_type 与 kind=image 描述，见 attachmentMetadata
//     与 attachmentBlockMetadata。
//
// 本文件的标识符都以 attachment 开头。

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"slices"
	"strconv"
	"strings"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// attachmentMaxBytes 是单个图片附件的大小上限 Image_Size_Limit：20 MiB，与 OpenCode 官方插件一致（需求 11.4）。
const attachmentMaxBytes int64 = 20 << 20

// attachmentMIMETypes 是可以发送的图片 MIME 类型（需求 11.3），都是小写的媒体类型。
var attachmentMIMETypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// attachmentAllowedText 是错误文本中的白名单写法，与 attachmentMIMETypes 一致。
const attachmentAllowedText = "image/png、image/jpeg、image/gif 或 image/webp"

// 事件与历史中的附件元数据。SDK 约定 Plugin_Event 的 payload 与 HistoryMessage.Metadata 用 attachments 键描述
// 附件，每项只含 name、mime_type 与 kind；Hub 的 publicAttachments 只转发这三项，并丢弃 name 为空的项。
const (
	attachmentMetadataKey = "attachments"
	attachmentKindImage   = "image"
)

// attachmentProblem 是消息被拒绝的原因。
type attachmentProblem string

const (
	attachmentProblemEmptyMessage  attachmentProblem = "empty_message"    // 既没有文本也没有附件（需求 10.10）
	attachmentProblemMIME          attachmentProblem = "unsupported_mime" // MIME 类型不在白名单中（需求 11.3）
	attachmentProblemNoImagePrompt attachmentProblem = "no_image_prompt"  // 未声明图片 prompt 能力（需求 11.6）
	attachmentProblemTooLarge      attachmentProblem = "too_large"        // 超过 attachmentMaxBytes（需求 11.4）
	attachmentProblemMissing       attachmentProblem = "missing"          // 本地文件不存在或 LocalPath 为空（需求 11.5）
	attachmentProblemUnreadable    attachmentProblem = "unreadable"       // 本地文件无法读取或不是普通文件（需求 11.5）
	attachmentProblemEmptyFile     attachmentProblem = "empty_file"       // 本地文件为空，不是有效的图片
)

// attachmentMsgNoImagePrompt 是 Initialize_Result 未声明图片 prompt 能力时的错误文本（需求 11.6）。
const attachmentMsgNoImagePrompt = "当前的 Kiro CLI 没有声明支持图片 prompt（promptCapabilities.image），" +
	"无法发送带图片附件的消息，请去掉图片后重新发送"

// attachmentError 是消息因附件（或既没有文本也没有附件）被整体拒绝时的参数错误。调用方原样返回给 Hub，并且
// 不再发出任何 ACP 请求。Error 是给用户看的中文说明，已脱敏；错误不保留底层的系统错误，因为它的文本含路径。
type attachmentError struct {
	// Problem 是被拒绝的原因。
	Problem attachmentProblem
	// Name 是出问题的附件名（attachmentBaseName 的结果，附件没有名称时为空）；与单个附件无关的原因
	// （空消息、未声明图片 prompt 能力）也为空。
	Name string
	msg  string
}

func (e *attachmentError) Error() string { return e.msg }

// attachmentErrEmptyMessage 是既没有文本也没有附件的消息的参数错误（需求 10.10），send 与新建会话可以直接返回它；
// 用 errors.Is 判断。
var attachmentErrEmptyMessage error = &attachmentError{
	Problem: attachmentProblemEmptyMessage,
	msg:     "消息既没有文本也没有附件，无法发送",
}

// attachmentMessageEmpty 报告消息是否既没有文本也没有附件，只有空白的文本算没有文本。调用方据此在调用 Kiro CLI
// 之前返回 attachmentErrEmptyMessage（需求 10.10）；attachmentPrompt 对这样的消息同样返回它。
func attachmentMessageEmpty(text string, attachments []pluginbridge.Attachment) bool {
	return strings.TrimSpace(text) == "" && len(attachments) == 0
}

// attachmentPrompt 校验消息并组装 session/prompt 的内容块：文本在前（只有空白时省略，否则原样保留），每个附件一个
// 带 mimeType 的 base64 image 内容块依次在后（需求 11.1、11.2）。imagePrompt 是已收到的 Initialize_Result 是否
// 声明了图片 prompt 能力（kiro.InitializeResult.SupportsImagePrompt）；没有附件时不看它。
//
// 消息不合格时返回 nil 与 *attachmentError，整条消息被拒绝（需求 10.10、11.3–11.6）。依次检查：既没有文本也没有
// 附件；每个附件的 MIME 类型；图片 prompt 能力；最后逐个读取本地文件（见 attachmentRead）。前三步不读文件。
// 函数不发任何 ACP 请求。内容块带全部图片数据，可能有数十 MiB，调用方不要记录它们。
func attachmentPrompt(text string, attachments []pluginbridge.Attachment, imagePrompt bool) ([]kiro.ContentBlock, error) {
	if attachmentMessageEmpty(text, attachments) {
		return nil, attachmentErrEmptyMessage
	}
	mimeTypes := make([]string, len(attachments))
	for i, att := range attachments {
		mediaType, ok := attachmentImageMIME(att.MIMEType)
		if !ok {
			return nil, attachmentMIMEError(i, att)
		}
		mimeTypes[i] = mediaType
	}
	if len(attachments) > 0 && !imagePrompt {
		return nil, &attachmentError{Problem: attachmentProblemNoImagePrompt, msg: attachmentMsgNoImagePrompt}
	}
	blocks := make([]kiro.ContentBlock, 0, 1+len(attachments))
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, kiro.TextBlock(text))
	}
	for i, att := range attachments {
		data, err := attachmentRead(i, att)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, kiro.ImageBlock(mimeTypes[i], base64.StdEncoding.EncodeToString(data)))
	}
	return blocks, nil
}

// attachmentRead 读出第 index 个（从 0 开始）附件的本地文件。LocalPath 为空、文件不存在、无法打开或读取、不是普通
// 文件（例如目录）、为空或超过 attachmentMaxBytes 时返回 *attachmentError（需求 11.4、11.5）。先按文件信息判断大小，
// 超限的文件不读取；读取时至多读 attachmentMaxBytes+1 字节，读取期间文件变大、超过上限时同样拒绝。
//
// 空文件也拒绝：它不是有效的图片，而且 kiro.ACPClient.Prompt 会拒绝没有数据的 image 内容块，那时 send 可能已经
// 发出了 session/load。
func attachmentRead(index int, att pluginbridge.Attachment) ([]byte, error) {
	if strings.TrimSpace(att.LocalPath) == "" {
		return nil, attachmentFileError(attachmentProblemMissing, index, att)
	}
	f, err := os.Open(att.LocalPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, attachmentFileError(attachmentProblemMissing, index, att)
		}
		return nil, attachmentFileError(attachmentProblemUnreadable, index, att)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, attachmentFileError(attachmentProblemUnreadable, index, att)
	}
	if info.Size() > attachmentMaxBytes {
		return nil, attachmentFileError(attachmentProblemTooLarge, index, att)
	}
	// 按文件大小预先分配，多留 bytes.MinRead 字节，读到 EOF 时不必再扩容。
	var buf bytes.Buffer
	buf.Grow(int(info.Size()) + bytes.MinRead)
	if _, err := buf.ReadFrom(io.LimitReader(f, attachmentMaxBytes+1)); err != nil {
		return nil, attachmentFileError(attachmentProblemUnreadable, index, att)
	}
	data := buf.Bytes()
	if int64(len(data)) > attachmentMaxBytes {
		return nil, attachmentFileError(attachmentProblemTooLarge, index, att)
	}
	if len(data) == 0 {
		return nil, attachmentFileError(attachmentProblemEmptyFile, index, att)
	}
	return data, nil
}

// attachmentMIMEAliases 把客户端使用的非标准写法映射为标准的媒体类型：有的客户端上传 JPEG（例如眼镜拍的照片）时
// 声明 image/jpg。发给 Kiro 的 mimeType 与事件、历史中的 mime_type 都用标准写法；错误文本列出的允许类型也只写标准写法。
var attachmentMIMEAliases = map[string]string{"image/jpg": "image/jpeg"}

// attachmentMediaType 返回 raw 的媒体类型：小写，去掉首尾空白与参数，非标准的别名换成标准写法（attachmentMIMEAliases），
// 例如 "Image/PNG; x=1" 得到 "image/png"，"image/jpg" 得到 "image/jpeg"。参数写错不影响媒体类型；raw 为空或媒体类型
// 本身无法解析时返回空串。
func attachmentMediaType(raw string) string {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return ""
	}
	if standard, ok := attachmentMIMEAliases[mediaType]; ok {
		return standard
	}
	return mediaType
}

// attachmentImageMIME 返回附件声明的 MIME 类型规范化后的媒体类型（见 attachmentMediaType），以及它是否在白名单
// attachmentMIMETypes 中；比较不区分大小写（需求 11.3）。
func attachmentImageMIME(raw string) (string, bool) {
	mediaType := attachmentMediaType(raw)
	return mediaType, slices.Contains(attachmentMIMETypes, mediaType)
}

// attachmentBaseName 返回附件名中可以外发的部分：去掉首尾空白，只保留最后一个 / 或 \ 之后的部分。Hub 传来的 Name
// 本应只是文件名，这里防止本地路径经附件名进入错误文本、事件与历史（需求 11.5、11.7）。结果可能为空。
func attachmentBaseName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = strings.TrimSpace(name[i+1:])
	}
	return name
}

// attachmentImageName 返回第 index 个（从 0 开始）图片在事件与历史中的 name：附件名（见 attachmentBaseName）为空时
// 由插件生成“图片 1”“图片 2”……
func attachmentImageName(name string, index int) string {
	if base := attachmentBaseName(name); base != "" {
		return base
	}
	return "图片 " + strconv.Itoa(index+1)
}

// attachmentSubject 返回错误文本中指代第 index 个（从 0 开始）附件的主语：有附件名时为 附件“<名称>”，否则为
// “第 N 个附件”。
func attachmentSubject(name string, index int) string {
	if name == "" {
		return "第 " + strconv.Itoa(index+1) + " 个附件"
	}
	return "附件“" + name + "”"
}

// attachmentNewError 构造第 index 个附件的错误：文本为 attachmentSubject 加上 detail，经 redact.Text 脱敏。
func attachmentNewError(problem attachmentProblem, index int, att pluginbridge.Attachment, detail string) *attachmentError {
	name := attachmentBaseName(att.Name)
	return &attachmentError{Problem: problem, Name: name, msg: redact.Text(attachmentSubject(name, index) + detail)}
}

// attachmentMIMEError 构造 MIME 类型不受支持的错误：指出附件名与它声明的 MIME 类型（需求 11.3）。媒体类型能解析时
// 只写出小写的媒体类型，不写参数；不能解析时写出去掉首尾空白的原值。
func attachmentMIMEError(index int, att pluginbridge.Attachment) *attachmentError {
	shown := attachmentMediaType(att.MIMEType)
	if shown == "" {
		shown = strings.TrimSpace(att.MIMEType)
	}
	detail := "没有声明 MIME 类型"
	if shown != "" {
		detail = "的 MIME 类型 " + shown + " 不受支持"
	}
	return attachmentNewError(attachmentProblemMIME, index, att, detail+"：只能发送 "+attachmentAllowedText+" 格式的图片")
}

// attachmentFileError 构造本地文件相关的错误（需求 11.4、11.5），文本不含路径。
func attachmentFileError(problem attachmentProblem, index int, att pluginbridge.Attachment) *attachmentError {
	var detail string
	switch problem {
	case attachmentProblemTooLarge:
		detail = fmt.Sprintf("超过单个附件 %d MiB 的大小上限，请压缩后重新发送", attachmentMaxBytes>>20)
	case attachmentProblemMissing:
		detail = "的本地文件不存在，请重新添加该附件后发送"
	case attachmentProblemEmptyFile:
		detail = "是空文件，请重新添加该附件后发送"
	default:
		detail = "的本地文件无法读取，请重新添加该附件后发送"
	}
	return attachmentNewError(problem, index, att, detail)
}

// attachmentMetadata 返回消息附件在 Plugin_Event 与 History_Stream 中的描述（需求 11.7），供事件映射与历史流的
// 实时 Turn 使用：每个附件一项，只含 name（见 attachmentImageName）、mime_type（规范化的媒体类型）与 kind（恒为
// image，插件只发送图片），不含 LocalPath、URI 或图片数据。调用方只对已通过 attachmentPrompt 校验的附件调用，把
// 结果放在 payload 或 HistoryMessage.Metadata 的 attachmentMetadataKey 键下。没有附件时返回 nil。
func attachmentMetadata(attachments []pluginbridge.Attachment) []map[string]any {
	if len(attachments) == 0 {
		return nil
	}
	out := make([]map[string]any, len(attachments))
	for i, att := range attachments {
		out[i] = attachmentMetaEntry(attachmentImageName(att.Name, i), att.MIMEType)
	}
	return out
}

// attachmentBlockMetadata 返回 ACP 内容块中图片的描述，格式同 attachmentMetadata，用于 session/load 的回放、
// _kiro/session/history 的用户消息，以及 SessionManager 记录的 prompt（数据已删去）。这些图片内容块常带完整的
// base64 数据，但没有文件名：name 按图片出现的顺序生成“图片 1”“图片 2”……，data 与 uri 一律不带出（检查点 6 的
// 决定 #18）。其他类型的内容块被跳过；没有图片时返回 nil。
func attachmentBlockMetadata(blocks []kiro.ContentBlock) []map[string]any {
	var out []map[string]any
	for _, b := range blocks {
		if b.Type == kiro.ContentTypeImage {
			out = append(out, attachmentMetaEntry(attachmentImageName("", len(out)), b.MimeType))
		}
	}
	return out
}

// attachmentMetaEntry 返回一个图片的描述 {name, mime_type, kind}；mime_type 无法解析时为空串。
func attachmentMetaEntry(name, mimeType string) map[string]any {
	return map[string]any{
		"name":      name,
		"mime_type": attachmentMediaType(mimeType),
		"kind":      attachmentKindImage,
	}
}
