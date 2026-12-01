package fakeacp

import (
	"encoding/base64"
	"strings"
	"time"
)

// 会话正文按“持久化的行”建模，与实测一致：
//
//   - 每个会话以一行不产生任何 update 的元数据行开头（ID 形如 context_snapshot_<uuid>）。
//   - 每个 Turn 依次是：用户消息行（ID 为用户消息 ID，产生同一 messageId 的文本与图片 user_message_chunk）、
//     turn_start 行（<executionId>-turn-start）、各步骤的行（回复与思考 <id>-say；工具调用 <toolu>-call 与
//     <toolu>-result；引导消息 steer-<uuid>）、turn_completion 行（<executionId>-usage）与 turn_end 行
//     （<executionId>-turn-end）；有引导消息的 Turn 在 turn_end 之后另有边界标记行（steering_boundary_<uuid>）。
//   - replayLimit 与 history 的 limit 计的是行；窗口的起点向前对齐到所在 Turn 的用户消息行（“对齐到消息边界”），
//     引导消息行不是边界（3.8.0 实测），场景标为 WindowEdge 的除外。
//     实测：只有一个 Turn 的会话以 replayLimit 4 加载，回放 7 条 update，replayWindow 为
//     {hasMore:true, remainingOlder:1, oldestLoadedMessageId:<用户消息 ID>}；以 turn_end 为游标、limit 2 读历史，
//     得到 5 条 update，hasMore 为 true；再以用户消息 ID 为游标，得到 0 条，hasMore 为 false。
//   - 回放末尾另有一条 session_usage（会话有已完成的 Turn 时）；history 不含它，也不含 `_meta.kiro.replay`。
//
// 默认的 history limit 为 50，上限 200（推测，源码）。
const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 200
)

// row 是会话正文中的一行。
type row struct {
	id    string
	turn  int  // 所属 Turn 的序号；-1 为会话元数据行
	first bool // Turn 的用户消息行
	// edge 为 true 时窗口的起点也可以停在这一行（场景标为 WindowEdge 的引导消息）。
	edge    bool
	updates []obj
}

// liveTurnState 是一个尚未结束的 Turn 在正文中的状态，用于为其他进程的加载合成收尾。
type liveTurnState struct {
	execID    string
	owner     *instance // nil 表示场景声明的其他客户端
	openTools []toolInfo
}

func (s *session) appendRow(r *row) { s.rows = append(s.rows, r) }

// lastRow 返回最后一行（会话为空时返回 nil）。
func (s *session) lastRow() *row {
	if len(s.rows) == 0 {
		return nil
	}
	return s.rows[len(s.rows)-1]
}

// alignStart 把窗口起点向前对齐到所在 Turn 的第一行（用户消息行），遇到标为窗口边界的行（edge）时停在那里。
func alignStart(rows []*row, start int) int {
	if start <= 0 || start >= len(rows) {
		return max(start, 0)
	}
	t := rows[start].turn
	if t < 0 {
		return start
	}
	for start > 0 && !rows[start].first && !rows[start].edge && rows[start-1].turn == t {
		start--
	}
	return start
}

// replayStart 返回 replayLimit 对应的窗口起点；limit 不大于 0 时回放全部行。
func replayStart(rows []*row, limit int) int {
	if limit <= 0 || limit >= len(rows) {
		return 0
	}
	return alignStart(rows, len(rows)-limit)
}

// renderRows 输出若干行的 update；replay 为 true 时每条都带 `_meta.kiro.replay: true`。
func renderRows(rows []*row, replay bool) []obj {
	var out []obj
	for _, r := range rows {
		for _, u := range r.updates {
			if replay {
				out = append(out, withReplay(u))
			} else {
				out = append(out, cloneUpdate(u))
			}
		}
	}
	return out
}

// withReplay 复制 update 并在 `_meta.kiro` 中加入 replay 标记。
func withReplay(u obj) obj {
	c := cloneUpdate(u)
	meta, _ := c["_meta"].(obj)
	kiro, _ := meta["kiro"].(obj)
	if kiro == nil {
		kiro = obj{}
	}
	kiro["replay"] = true
	if meta == nil {
		meta = obj{}
	}
	meta["kiro"] = kiro
	c["_meta"] = meta
	return c
}

// cloneUpdate 复制 update 顶层、`_meta` 与 `_meta.kiro` 三层 map（其余部分只读共享）。
func cloneUpdate(u obj) obj {
	c := make(obj, len(u))
	for k, v := range u {
		c[k] = v
	}
	if meta, ok := c["_meta"].(obj); ok {
		mc := make(obj, len(meta))
		for k, v := range meta {
			mc[k] = v
		}
		if kiro, ok := mc["kiro"].(obj); ok {
			kc := make(obj, len(kiro))
			for k, v := range kiro {
				kc[k] = v
			}
			mc["kiro"] = kc
		}
		c["_meta"] = mc
	}
	return c
}

// historyPage 实现 `_kiro/session/history`：返回游标之前（不含游标本身）的窗口。
// 游标为空或未知时 found 为 false，调用方应返回 {"updates":[],"hasMore":false}。
func historyPage(rows []*row, before string, limit int) (updates []obj, hasMore bool, oldest string, found bool) {
	if before == "" {
		return nil, false, "", false
	}
	idx := -1
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].id == before {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false, "", false
	}
	if idx == 0 {
		return nil, false, "", true
	}
	start := alignStart(rows, max(idx-limit, 0))
	return renderRows(rows[start:idx], false), start > 0, rows[start].id, true
}

// completedTurns 返回已经有 turn_end 行的 Turn 数，用于回放末尾的 session_usage。
func (s *session) completedTurns() int {
	n := 0
	for _, r := range s.rows {
		if strings.HasSuffix(r.id, "-turn-end") {
			n++
		}
	}
	return n
}

// imageContent 构造图片内容块；data 为空时使用内置的 1x1 PNG。
func imageContent(mime, data string) obj {
	if mime == "" {
		mime = "image/png"
	}
	if data == "" {
		data = onePixelPNG
	}
	return obj{"data": data, "mimeType": mime, "type": "image"}
}

// promptContent 是收到的 prompt 内容块中与正文有关的部分。
type promptContent struct {
	text   string
	images []obj // 原样保存的 image 内容块（含 base64 数据）
}

// buildUserRow 生成用户消息行。
func buildUserRow(turn int, msgID, tag string, at time.Time, pc promptContent) *row {
	r := &row{id: msgID, turn: turn, first: true}
	if pc.text != "" || len(pc.images) == 0 {
		r.updates = append(r.updates, storedUserChunk(msgID, tag, at, obj{"text": pc.text, "type": "text"}))
	}
	for _, img := range pc.images {
		r.updates = append(r.updates, storedUserChunk(msgID, tag, at, img))
	}
	return r
}

// seedTurn 把场景预置的历史 Turn 写成正文行；running 为 true 时不写结束行，返回进行中的状态。
func (s *session) seedTurn(spec TurnSpec, at time.Time, running bool) *liveTurnState {
	turn := s.turnCount
	s.turnCount++
	execID := newUUID()
	tag := "prompt_" + newUUID()
	pc := promptContent{}
	if spec.User != nil {
		pc.text = spec.User.Text
		for _, img := range spec.User.Images {
			pc.images = append(pc.images, imageContent(img.MimeType, img.Data))
		}
	}
	if pc.text == "" && len(pc.images) == 0 {
		pc.text = "<预置的用户消息>"
	}
	tick := func() time.Time { at = at.Add(time.Second); return at }
	s.appendRow(buildUserRow(turn, newUUID(), tag, tick(), pc))
	s.appendRow(&row{id: execID + "-turn-start", turn: turn, updates: []obj{turnStartUpdate(execID, tag, tick())}})
	state := &liveTurnState{execID: execID}
	var used, steered []string
	for _, st := range spec.Steps {
		switch st.Type {
		case StepSteer:
			id := "steer-" + newUUID()
			steered = append(steered, id)
			s.appendRow(&row{id: id, turn: turn, edge: st.WindowEdge, updates: []obj{storedSteerChunk(id, st.Text, tick())}})
		case StepThought, StepMessage:
			kind := "agent_message_chunk"
			if st.Type == StepThought {
				kind = "agent_thought_chunk"
			}
			id := newUUID() + "-say"
			s.appendRow(&row{id: id, turn: turn, updates: []obj{storedChunk(kind, s.mode, execID, id, st.Text, tick())}})
		case StepTool:
			t := toolFromStep(st)
			used = append(used, "execute_pwsh")
			s.appendRow(&row{id: t.toolUseID + "-call", turn: turn, updates: []obj{storedToolCall(t, s.mode, execID, tick()), contextUsage(0.73)}})
			if running {
				state.openTools = append(state.openTools, t)
				continue
			}
			status, reason := "completed", ""
			if st.Fail {
				status, reason = "failed", "error"
			}
			s.appendRow(&row{id: t.toolUseID + "-result", turn: turn, updates: []obj{storedToolResult(t, s.mode, execID, status, st.Output, reason, tick())}})
		}
	}
	if running {
		return state
	}
	if last := s.lastRow(); last != nil && last.turn == turn {
		last.updates = append(last.updates, contextUsage(0.74))
	}
	stop := nonEmpty(spec.StopReason, "end_turn")
	status := "success"
	if stop == "cancelled" {
		status = "aborted"
	}
	if spec.Error != nil {
		status, stop = "failed", "error"
	}
	completion := withStoredID(turnCompletion(execID, status, 2*time.Second, used), execID+"-usage", tick())
	s.appendRow(&row{id: execID + "-usage", turn: turn, updates: []obj{completion}})
	s.appendRow(&row{id: execID + "-turn-end", turn: turn, updates: []obj{turnEndUpdate(execID, stop, tick())}})
	if len(steered) > 0 {
		id := "steering_boundary_" + newUUID()
		s.appendRow(&row{id: id, turn: turn, updates: []obj{storedSteeringBoundary(id, steered, tick())}})
	}
	return nil
}

// withStoredID 为持久化的 session_info_update 补上 messageId 与 timestamp（实时版本没有）。
func withStoredID(u obj, messageID string, at time.Time) obj {
	c := cloneUpdate(u)
	kiro := c["_meta"].(obj)["kiro"].(obj)
	kiro["messageId"] = messageID
	kiro["timestamp"] = timestamp(at)
	return c
}

func toolFromStep(st Step) toolInfo {
	id := newToolUseID()
	cmd := nonEmpty(st.Command, "echo hello")
	return toolInfo{
		toolUseID:  id,
		toolCallID: "run_command_" + id,
		title:      nonEmpty(st.Title, "Run "+cmd),
		command:    cmd,
		kind:       nonEmpty(st.Kind, "execute"),
	}
}

// decodeImage 检查 image 内容块的 base64 数据能否解码。
func decodeImage(data string) bool {
	if data == "" {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(data)
	return err == nil
}
