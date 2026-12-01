package adapter

// 本文件实现会话正文的读取（任务 20.2；设计 History Reading 第 1–4 步与检查点 6 的 D8；需求 9.7、9.8、10.11、11.7、
// 17.10、17.11），供 verifyVisibility（send.go，20.2）与 History_Stream（history.go，25.1）共用。tasks.md 写的是在
// history.go 中实现，为了让 20.2 与 25.1 可以各改各的文件，单独放在本文件，归 20.2。
//
// _kiro/session/history 只有带 beforeMessageId 时才返回内容，游标只能取自回放或实时更新，因此读取分两步：先以
// replayLimit 加载会话（会话已打开时直接用 SessionManager 缓存的正文），得到最近的若干行与 replayWindow 游标；内容不够
// 时再以游标向前翻页，直到够用或 hasMore 为 false。插件从不以空游标调用 history（需求 17.10）。

import (
	"context"
	"errors"
	"slices"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// bodyWhat 是读取失败时错误消息中的操作名（“读取会话正文失败：……”）。
	bodyWhat = "读取会话正文"
	// bodyMaxPages 是一次读取向前翻页的上限，防止异常的游标让读取无限进行。
	bodyMaxPages = 1000
)

// errBodyReleased 表示取得计数之后、读取缓存的正文之前，会话随 Kiro CLI 进程退出而关闭。
var errBodyReleased = errors.New("会话已随 Kiro CLI 进程退出而关闭，请重试")

// bodyLogReadFailed 是读取失败时的日志（会话 ID 放在 session_id 字段，错误经 errField 记录）。
const bodyLogReadFailed redact.Message = "读取会话正文失败"

// bodyState 是正文读取的状态。读取不需要跨调用的状态：会话的打开与关闭由 SessionManager 的使用计数负责。
type bodyState struct{}

func newBodyState() *bodyState { return &bodyState{} }

// sessionBody 是 readSessionBody 读到的会话正文。
type sessionBody struct {
	// Entries 按时间从旧到新：向前翻页得到的历史在前，随后是加载的回放（会话已打开时为缓存的回放），再是之后的实时更新与
	// 插件发出的 prompt（kiro.TranscriptEntry.Prompt，按 user_message_chunk 的形状补上，Kiro 不回显用户消息）。
	//   - 回放与翻页得到的条目 Replay 为 true，只用于重建状态，不是实时事件（需求 13.5）；翻页得到的条目 RunID 为空。
	//   - 图片内容块的 base64 数据已删去，只剩 type 与 mimeType（需求 11.7）。
	//   - Synthetic_Closure（boundarySource 为 recovered，或 messageId 以 -synthetic 结尾：其他客户端尚未结束的 Turn 的合成
	//     工具失败结果与 turn_end）保留在原位并标注 SyntheticClosure（需求 17.11）。它们不是 Turn 的结果：调用方跳过它们，
	//     以它们收尾的 Turn 按“可能仍在其他客户端进行”处理；readSessionBody 自己从不把它们的 messageId 当作游标。
	//   - 思考片段（agent_thought_chunk）与各种状态更新原样保留，由调用方按需排除。
	Entries []kiro.TranscriptEntry
	// Complete 为 true 表示 Entries 已到达会话开头：加载响应（或缓存的正文）没有 replayWindow、replayWindow.hasMore 为
	// false、会话由本进程新建，或最后一页 _kiro/session/history 的 hasMore 为 false。enough 提前满足、游标没有前进或出错
	// 时为 false。
	Complete bool
	// WasOpen 为 true 表示读取开始时会话已经打开（例如有插件发起的 Active_Turn），用的是 SessionManager 缓存的正文，没有
	// 重新加载；只要其他使用者（例如该 Turn）的计数还在，读取结束后会话就保持打开（需求 9.8）。它在取得计数之前判断，
	// 其他使用者恰好在这之间释放时，读取会重新加载，WasOpen 仍为 true。
	WasOpen bool
}

// readSessionBody 读取会话正文（设计 History Reading）：
//  1. 经 a.sessionRecord 确认会话在 session/list 中并取得 cwd（需求 9.3），然后 a.sm.Acquire 取得一个使用计数：会话未打开
//     时在发送锁下以 replayLimit 加载，得到回放与 replayWindow；会话已打开时只增加计数，不重复加载。随后用 a.sm.Transcript
//     缓存的正文（加载的回放，或已打开会话的回放与实时更新）。
//  2. enough 返回 false 且还有更早的内容时，以游标调用 a.client.ReadHistory 向前翻页（limit 为 a.historyPageLimit）：第一个
//     游标是 replayWindow.oldestLoadedMessageId，之后是上一页的 oldestLoadedMessageId（缺失时取该页最早的 messageId），
//     直到 enough 返回 true、hasMore 为 false 或游标没有前进；从不以空游标调用。enough 为 nil 时读到会话开头为止。
//  3. 返回之前释放计数，包括出错与 ctx 结束（计数归零即 session/close，返回时关闭已经完成，需求 9.7）；会话有插件发起的
//     Active_Turn 或其他进行中的读取、动作时保持打开（需求 9.8）。
//
// 还有更早的内容、需要决定是否翻页时，enough 以截至此刻的 Entries 调用：取得缓存的正文之后一次，之后每页历史之后一次
// （已到会话开头时不再调用）。它必须很快返回，不得持有锁或阻塞，也不要修改切片。ctx 约束整个读取（等待发送锁、加载与
// 翻页）：ctx 结束或某一步失败时停止，返回已经读到的部分与 a.mapError 映射后的错误（verifyVisibility 据此在期限内返回
// Visible 为 false）。会话 ID 为空时返回参数错误，会话不在 session/list 中时返回 errSessionNotFound，两者都不加载会话。
//
// 会取得发送锁并发出 ACP 请求：不要在 SessionManager 的钩子中调用。
// 调用方：send.go 的 VerifyVisibility（20.2）、history.go 的 ReadHistoryStream（25.1）。
func (a *Adapter) readSessionBody(ctx context.Context, sessionID string, enough func([]kiro.TranscriptEntry) bool) (sessionBody, error) {
	if sessionID == "" {
		return sessionBody{}, invalidParams("缺少要读取的 Kiro 会话 ID")
	}
	rec, found, err := a.sessionRecord(ctx, sessionID)
	if err != nil {
		return sessionBody{}, err
	}
	if !found {
		return sessionBody{}, errSessionNotFound(sessionID)
	}
	wasOpen := a.sm.IsOpen(sessionID)
	lease, err := a.sm.Acquire(ctx, sessionID, rec.Cwd)
	if err != nil {
		return sessionBody{}, a.bodyFail(sessionID, err)
	}
	defer lease.Release()
	tr, ok := a.sm.Transcript(sessionID)
	if !ok {
		return sessionBody{}, a.bodyFail(sessionID, errBodyReleased)
	}

	body := sessionBody{Entries: tr.Entries, WasOpen: wasOpen}
	cursor := ""
	if w := tr.ReplayWindow; w == nil || !w.HasMore {
		body.Complete = true
	} else if cursor = w.OldestLoadedMessageID; cursor == "" {
		cursor = bodyOldestMessageID(body.Entries)
	}
	for pages := 0; !body.Complete && cursor != "" && pages < bodyMaxPages; pages++ {
		if enough != nil && enough(body.Entries) {
			break
		}
		page, err := a.client.ReadHistory(ctx, sessionID, cursor, a.historyPageLimit)
		if err != nil {
			return body, a.bodyFail(sessionID, err)
		}
		older := bodyHistoryEntries(page.Updates)
		body.Entries = append(older, body.Entries...)
		if !page.HasMore {
			body.Complete = true
			break
		}
		next := page.OldestLoadedMessageID
		if next == "" {
			next = bodyOldestMessageID(older)
		}
		if next == cursor {
			break // 游标没有前进：再翻也是同一页
		}
		cursor = next
	}
	return body, nil
}

// bodyFail 记录读取失败的日志（ctx 取消时不记录），返回映射后的错误。
func (a *Adapter) bodyFail(sessionID string, err error) error {
	if !errors.Is(err, context.Canceled) {
		a.log.Warn(bodyLogReadFailed, redact.String("session_id", sessionID), errField(err))
	}
	return a.mapError(err, bodyWhat)
}

// bodyHistoryEntries 把一页 _kiro/session/history 的更新转成正文条目：与回放一样标为 Replay，删去图片数据，标注
// Synthetic_Closure。
func bodyHistoryEntries(updates []kiro.SessionUpdate) []kiro.TranscriptEntry {
	out := make([]kiro.TranscriptEntry, 0, len(updates))
	for _, u := range updates {
		out = append(out, kiro.TranscriptEntry{
			Update:           bodyStripImages(u),
			Replay:           true,
			SyntheticClosure: kiro.IsSyntheticClosure(u),
		})
	}
	return out
}

// bodyOldestMessageID 返回条目中最早的可用作游标的 messageId：跳过 Synthetic_Closure（合成的行不在会话存储中）与插件
// 发出的 prompt；没有时返回空串。
func bodyOldestMessageID(entries []kiro.TranscriptEntry) string {
	for _, e := range entries {
		if e.SyntheticClosure || e.Prompt {
			continue
		}
		if id := e.Update.Meta.Kiro.MessageID; id != "" {
			return id
		}
	}
	return ""
}

// bodyStripImages 返回删去了图片 base64 数据的 u（历史中的用户图片带完整数据，需求 11.7）；u 引用的内容块与切片不被修改。
func bodyStripImages(u kiro.SessionUpdate) kiro.SessionUpdate {
	if c := u.Content; c != nil && c.Type == kiro.ContentTypeImage && c.Data != "" {
		block := *c
		block.Data = ""
		u.Content = &block
	}
	cloned := false
	for i, tc := range u.ToolContent {
		c := tc.Content
		if c == nil || c.Type != kiro.ContentTypeImage || c.Data == "" {
			continue
		}
		if !cloned {
			u.ToolContent = slices.Clone(u.ToolContent)
			cloned = true
		}
		block := *c
		block.Data = ""
		u.ToolContent[i].Content = &block
	}
	return u
}
