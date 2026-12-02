package adapter

// Feature: prism-plugin-kiro, Property 20: 图片附件编码与脱敏
// 覆盖：需求 11.1、11.2、11.7
//
// 随机生成合格的图片附件（0 到 3 张，MIME 类型大小写与 image/jpg 别名随机，文件内容随机，可无文本）经 send 发送：Fake 收到的
// session/prompt 内容块是（有文本时的）文本块加上带规范化 mimeType 与 base64 数据的 image 块；订阅收到的每个 Plugin_Event
// 与 Live 历史流的每个事件只呈现 name/mime_type/kind，不含本地路径与图片数据。另外随机生成带 base64 图片内容块的历史 Turn，
// 经整段回放与 _kiro/session/history 翻页两条路径读取，历史流同样只呈现 name/mime_type/kind，不含图片数据。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propDImageMIMEs 是图片的 MIME 写法与规范化后的媒体类型。
var propDImageMIMEs = [][2]string{
	{"image/png", "image/png"},
	{"Image/PNG", "image/png"},
	{"image/jpeg", "image/jpeg"},
	{"IMAGE/JPEG", "image/jpeg"},
	{"image/jpg", "image/jpeg"},
	{"image/gif", "image/gif"},
	{"image/webp", "image/webp"},
}

// propDImageNames 是附件名的候选，含空串、带目录与带本机路径的写法。
var propDImageNames = []string{"photo.png", "照片.JPG", "", `C:\Users\someone\secret\p.png`, "/home/someone/q.webp"}

// propDRandomData 返回 n 个随机字节与它们的 base64 编码。
func propDRandomData(r interface{ Intn(int) int }, n int) ([]byte, string) {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(r.Intn(256))
	}
	return data, base64.StdEncoding.EncodeToString(data)
}

// propDImageMeta 解析事件 payload 或历史消息 metadata 中的图片描述（经 JSON 往返，只取字符串字段）。
func propDImageMeta(v any) ([]map[string]string, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("图片描述应只含字符串字段：%s", raw)
	}
	return out, nil
}

// propDCheckImageMeta 检查 got 与 want 的 mime_type 逐项相同、kind 为 image、只含 name/mime_type/kind，且 name 是“图片 N”或
// 附件名中去掉目录之后的部分（names 给出各项可接受的附件名，可以为 nil）。
func propDCheckImageMeta(got []map[string]string, wantMIME []string, names []string) error {
	if len(got) != len(wantMIME) {
		return fmt.Errorf("应有 %d 张图片的描述，实际 %d 张：%v", len(wantMIME), len(got), got)
	}
	for i, m := range got {
		if len(m) != 3 || m["kind"] != "image" || m["mime_type"] != wantMIME[i] {
			return fmt.Errorf("第 %d 张图片应只含 name、mime_type=%s 与 kind=image，实际 %v", i+1, wantMIME[i], m)
		}
		ok := m["name"] == fmt.Sprintf("图片 %d", i+1)
		if !ok && i < len(names) {
			ok = m["name"] != "" && m["name"] == attachmentBaseName(names[i])
		}
		if !ok || strings.ContainsAny(m["name"], `/\`) {
			return fmt.Errorf("第 %d 张图片的 name 不正确：%q", i+1, m["name"])
		}
	}
	return nil
}

// propDForbidden 检查 wires 中没有任何一项含 forbidden 中的文本。
func propDForbidden(what string, wires []string, forbidden []string) error {
	for _, bad := range forbidden {
		for _, w := range wires {
			if strings.Contains(w, bad) {
				return fmt.Errorf("%s不应含 %.40q：%.200s", what, bad, w)
			}
		}
	}
	return nil
}

func TestPropertyImageAttachmentEncodingAndRedaction(t *testing.T) {
	dir := t.TempDir()
	propDCheck(t, 100, 20, func(seed int64) error {
		r := propDRand(seed)
		const sess = "sess_prop-d-image"

		// 历史中的图片：每个用户消息 0 到 2 张，数据是随机的 base64。
		m := propDPick(r, 1, 4)
		specs := propDTurnSpecs(r, "图片", m, 0)
		type histImg struct{ mimes []string }
		hist := make([]histImg, m)
		var forbidden []string
		for i := range specs {
			for j, n := 0, r.Intn(3); j < n; j++ {
				pair := propDImageMIMEs[r.Intn(len(propDImageMIMEs))]
				_, b64 := propDRandomData(r, 24+r.Intn(40))
				specs[i].User.Images = append(specs[i].User.Images, fakeacp.ImageSpec{MimeType: pair[0], Data: b64})
				hist[i].mimes = append(hist[i].mimes, pair[1])
				forbidden = append(forbidden, b64)
			}
		}
		sc := harnessSessionScenario(sess)
		sc.Sessions[0].Turns = specs
		h := harnessNew(t, sc)

		checkHistory := func(what string, events []pluginbridge.HistoryStreamEvent) error {
			var wires []string
			for _, ev := range events {
				if ev.Type != historyEventTurn || ev.Turn == nil || ev.Source != historySourceInitial {
					continue
				}
				data, err := json.Marshal(ev)
				if err != nil {
					return err
				}
				wires = append(wires, string(data))
				round := propDUserRound(*ev.Turn)
				if round < 1 || round > m {
					return fmt.Errorf("%s：无法识别的用户消息 %q", what, ev.Turn.Messages[0].Content)
				}
				meta, err := propDImageMeta(ev.Turn.Messages[0].Metadata[attachmentMetadataKey])
				if err != nil {
					return err
				}
				if err := propDCheckImageMeta(meta, hist[round-1].mimes, nil); err != nil {
					return fmt.Errorf("%s 第 %d 轮：%w", what, round, err)
				}
			}
			if len(wires) == 0 {
				return fmt.Errorf("%s：没有读到 Turn", what)
			}
			return propDForbidden(what+"的历史流事件", wires, forbidden)
		}
		if err := checkHistory("整段回放", historyTestRead(t, h, sess, 0)); err != nil {
			return err
		}
		w := historyTestWindowReader(t, h, propDPick(r, 1, 30), propDPick(r, 1, 3))
		if err := checkHistory("翻页读取", historyTestReadVia(t, h, w, sess, 0)); err != nil {
			return err
		}
		h.waitReleased(sess)

		// 经 send 发送的图片附件。
		n := r.Intn(4)
		var atts []pluginbridge.Attachment
		var wantBlocks []kiro.ContentBlock
		var wantMIME, names []string
		text := ""
		if n == 0 || r.Intn(2) == 0 {
			text = fmt.Sprintf("请看图 %d", seed&0xffff)
		}
		if text != "" {
			wantBlocks = append(wantBlocks, kiro.TextBlock(text))
		}
		sentPaths := []string{}
		sentData := []string{}
		for i := 0; i < n; i++ {
			pair := propDImageMIMEs[r.Intn(len(propDImageMIMEs))]
			data, b64 := propDRandomData(r, 24+r.Intn(200))
			path := filepath.Join(dir, fmt.Sprintf("img-%d-%d.bin", seed&0xffff, i))
			if err := os.WriteFile(path, data, 0o600); err != nil {
				return err
			}
			name := propDImageNames[r.Intn(len(propDImageNames))]
			atts = append(atts, pluginbridge.Attachment{Name: name, MIMEType: pair[0], LocalPath: path})
			wantBlocks = append(wantBlocks, kiro.ImageBlock(pair[1], b64))
			wantMIME, names = append(wantMIME, pair[1]), append(names, name)
			sentPaths = append(sentPaths, path, filepath.ToSlash(path), strings.ReplaceAll(path, `\`, `\\`))
			sentData = append(sentData, b64)
		}

		sub := h.subscribe(h.native(sess))
		hs := h.readHistory(h.native(sess), pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 1, Live: true})
		hs.waitFor("page_end", func(e pluginbridge.HistoryStreamEvent) bool { return e.Type == historyEventPageEnd })
		h.waitReleased(sess)

		mark := h.mark()
		receipt, err := h.a.Send(h.reqCtx(), h.native(sess), harnessMessage(text, atts...))
		if err != nil || !receipt.Accepted {
			return fmt.Errorf("send 应成功：%+v、%v", receipt, err)
		}
		prompt, ok := sendTestFirst(h.requestsSince(mark), kiro.MethodSessionPrompt)
		if !ok {
			return fmt.Errorf("Fake 没有收到 session/prompt")
		}
		var p struct {
			Prompt []kiro.ContentBlock `json:"prompt"`
		}
		if err := json.Unmarshal(prompt.Params, &p); err != nil {
			return err
		}
		if !reflect.DeepEqual(p.Prompt, wantBlocks) {
			return fmt.Errorf("prompt 内容块应为文本块加 base64 的 image 块（%d 块），实际 %d 块", len(wantBlocks), len(p.Prompt))
		}

		turn, ok := h.sm.Turn(receipt.NativeMessageID)
		if !ok {
			return fmt.Errorf("找不到 Turn %s", receipt.NativeMessageID)
		}
		h.waitTurn(turn)
		term := sub.waitFor("终态事件", subscribeTestIsTerminal)
		turnID := turn.Snapshot().UserMessageID
		final := hs.waitFor("最终内容", func(e pluginbridge.HistoryStreamEvent) bool {
			return e.Source == historySourceLive && e.Turn != nil && e.Turn.TurnID == turnID && historyTestStatus(e) == statusCompleted
		})

		events := subscribeTestFlush(t, h, sub, sess)
		var wires []string
		for _, e := range events {
			wires = append(wires, eventsTestWire(t, e))
			if meta, ok := e.Payload[attachmentMetadataKey]; ok {
				got, err := propDImageMeta(meta)
				if err != nil {
					return err
				}
				if err := propDCheckImageMeta(got, wantMIME, names); err != nil {
					return fmt.Errorf("事件 %s：%w", e.Type, err)
				}
			}
		}
		if got, err := propDImageMeta(term.Payload[attachmentMetadataKey]); err != nil {
			return err
		} else if err := propDCheckImageMeta(got, wantMIME, names); err != nil {
			return fmt.Errorf("终态事件：%w", err)
		}
		for _, e := range hs.snapshot() {
			data, err := json.Marshal(e)
			if err != nil {
				return err
			}
			wires = append(wires, string(data))
		}
		got, err := propDImageMeta(final.Turn.Messages[0].Metadata[attachmentMetadataKey])
		if err != nil {
			return err
		}
		if err := propDCheckImageMeta(got, wantMIME, names); err != nil {
			return fmt.Errorf("Live 历史流的用户消息：%w", err)
		}
		return propDForbidden("事件与 Live 历史流", wires, append(sentPaths, sentData...))
	})
}
