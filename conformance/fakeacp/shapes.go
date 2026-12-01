package fakeacp

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 本文件构造 session/update 与各类通知的线上形状，键名逐项取自 testdata 夹具。
// 实时更新与持久化更新（回放与 `_kiro/session/history`）的 `_meta.kiro` 不同：
// 实时的回复片段只有 executionId、replayId 与 turnId；持久化的另有 agentMode、messageId 与 timestamp。

// syntheticToolOutput 是另一个进程的 Turn 进行中时，回放为未完成的工具调用合成的结果文本（逐字取自实测）。
const syntheticToolOutput = "This tool was interrupted before it reported a result, so it may or may not have taken effect."

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// newToolUseID 生成形如 toolu_bdrk_<22 位字母数字> 的工具调用 ID（toolCallId 为 run_command_ 加上它）。
func newToolUseID() string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	var b [22]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return "toolu_bdrk_" + string(b[:])
}

func itoa(n int) string { return strconv.Itoa(n) }

// timestamp 以实测的格式（毫秒、UTC、Z 结尾）输出时间。
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func parseTime(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

func sessionUpdate(sessionID string, update any) obj {
	return obj{"sessionId": sessionID, "update": update}
}

func infoUpdate(kiro obj) obj {
	return obj{"_meta": obj{"kiro": kiro}, "sessionUpdate": "session_info_update"}
}

func userMessageIDAssigned(userMessageID string) obj {
	return infoUpdate(obj{"kind": "user_message_id_assigned", "userMessageId": userMessageID})
}

func focusTitle(title string) obj {
	u := infoUpdate(obj{"focus": obj{"title": title}, "kind": "focus_update", "title": title})
	u["title"] = title
	return u
}

func focusStatus(status string, turnActive bool) obj {
	return infoUpdate(obj{
		"activity": obj{"pausedWorkflows": 0, "runningWorkflows": 0, "turnActive": turnActive},
		"focus":    obj{"status": status},
		"kind":     "focus_update",
		"status":   status,
	})
}

func turnStartUpdate(execID, tag string, at time.Time) obj {
	return infoUpdate(obj{
		"boundarySource": "observed", "executionId": execID, "kind": "turn_start",
		"messageId": execID + "-turn-start", "timestamp": timestamp(at), "turnId": execID,
		"turnStart": true, "userMessageTag": tag,
	})
}

func turnEndUpdate(execID, stopReason string, at time.Time) obj {
	return infoUpdate(obj{
		"boundarySource": "observed", "executionId": execID, "kind": "turn_end",
		"messageId": execID + "-turn-end", "stopReason": stopReason, "timestamp": timestamp(at),
		"turnEnd": obj{"stopReason": stopReason}, "turnId": execID,
	})
}

// syntheticTurnEnd 是另一个进程的 Turn 进行中时回放末尾合成的 turn_end（boundarySource 为 recovered）。
func syntheticTurnEnd(sessionID, execID string, at time.Time) obj {
	return infoUpdate(obj{
		"boundarySource": "recovered", "executionId": execID, "kind": "turn_end",
		"messageId": sessionID + "-" + execID + "-turn-end-synthetic", "stopReason": "cancelled",
		"timestamp": timestamp(at), "turnEnd": obj{"stopReason": "cancelled"}, "turnId": execID,
	})
}

func syntheticToolResult(execID, toolUseID, toolCallID, title string, at time.Time) obj {
	return obj{
		"_meta":         obj{"kiro": obj{"executionId": execID, "messageId": toolUseID + "-result-synthetic", "timestamp": timestamp(at)}},
		"content":       []any{obj{"content": obj{"text": syntheticToolOutput, "type": "text"}, "type": "content"}},
		"rawOutput":     syntheticToolOutput,
		"sessionUpdate": "tool_call_update",
		"status":        "failed",
		"title":         title,
		"toolCallId":    toolCallID,
	}
}

func contextUsage(pct float64) obj {
	return infoUpdate(obj{"contextUsage": obj{"usagePercentage": pct}, "kind": "context_usage", "usagePercentage": pct})
}

func contextUsageBreakdown(pct float64) obj {
	part := func(tokens int) obj { return obj{"percent": 0, "tokens": tokens} }
	return infoUpdate(obj{
		"breakdown": obj{
			"contextFiles":  obj{"items": []any{}, "percent": 0, "tokens": 0},
			"kiroResponses": part(0),
			"memory":        part(0),
			"sessionFiles":  obj{"items": []any{}, "percent": 0, "tokens": 0},
			"tools":         obj{"builtin": obj{"percent": 0.5, "tokens": 4543}, "mcp": part(0), "percent": 0.5, "tokens": 4543},
			"yourPrompts":   part(0),
		},
		"contextUsage":           obj{"summarizationThreshold": 80, "usagePercentage": pct},
		"kind":                   "context_usage",
		"summarizationThreshold": 80,
		"usagePercentage":        pct,
	})
}

func sessionUsage(credits float64) obj {
	list := []any{}
	if credits > 0 {
		list = append(list, obj{"unit": "credit", "unitPlural": "credits", "usage": credits})
	}
	return infoUpdate(obj{"credits": list, "kind": "session_usage"})
}

// turnCompletion 构造 turn_completion；status 为 success、aborted 或 failed。
func turnCompletion(execID, status string, elapsed time.Duration, usedTools []string) obj {
	kiro := obj{"elapsedTime": elapsed.Milliseconds(), "executionId": execID, "kind": "turn_completion", "status": status, "turnId": execID}
	switch status {
	case "success":
		summary := obj{"unit": "credit", "unitPlural": "credits", "usage": creditsPerTurn}
		if len(usedTools) > 0 {
			summary["usedTools"] = usedTools
		}
		kiro["promptTurnSummaries"] = []any{summary}
		kiro["requestIds"] = []string{zeroUUID}
	case "aborted":
		kiro["promptTurnSummaries"] = []any{}
		kiro["requestIds"] = []string{zeroUUID}
	default:
		kiro["promptTurnSummaries"] = []any{}
	}
	return infoUpdate(kiro)
}

func displayError(e *rpcError) obj {
	errorType, retry := "", ""
	if m, ok := e.Data.(obj); ok {
		errorType, _ = m["errorType"].(string)
		retry, _ = m["retryErrorType"].(string)
	}
	inner := obj{"errorType": errorType, "message": e.Message, "retryErrorType": retry}
	return infoUpdate(obj{"displayError": inner, "errorType": errorType, "kind": "display_error", "message": e.Message, "retryErrorType": retry})
}

// liveChunk 是实时的 agent_message_chunk 或 agent_thought_chunk。
func liveChunk(kind, execID, replayID, text string) obj {
	return obj{
		"_meta":         obj{"kiro": obj{"executionId": execID, "replayId": replayID, "turnId": execID}},
		"content":       obj{"text": text, "type": "text"},
		"sessionUpdate": kind,
	}
}

// storedChunk 是回放与历史中的回复或思考（一个步骤的片段合并为一条）。
func storedChunk(kind, agentMode, execID, messageID, text string, at time.Time) obj {
	return obj{
		"_meta": obj{"kiro": obj{"agentMode": agentMode, "executionId": execID, "messageId": messageID,
			"timestamp": timestamp(at), "turnId": execID}},
		"content":       obj{"text": text, "type": "text"},
		"sessionUpdate": kind,
	}
}

func storedUserChunk(messageID, tag string, at time.Time, content obj) obj {
	return obj{
		"_meta":         obj{"kiro": obj{"messageId": messageID, "timestamp": timestamp(at), "userMessageTag": tag}},
		"content":       content,
		"sessionUpdate": "user_message_chunk",
	}
}

// storedSteerChunk 是回放与历史中经 `_session/steer` 投递的引导消息（3.8.0 实测）：source 为 steer，没有 userMessageTag。
func storedSteerChunk(messageID, text string, at time.Time) obj {
	return obj{
		"_meta":         obj{"kiro": obj{"messageId": messageID, "source": "steer", "timestamp": timestamp(at)}},
		"content":       obj{"text": text, "type": "text"},
		"sessionUpdate": "user_message_chunk",
	}
}

// storedSteeringBoundary 是 Turn 结束后写入的引导边界标记（3.8.0 实测）：文本为空，steeringClearedIds 列出已清除的
// 引导消息。
func storedSteeringBoundary(messageID string, cleared []string, at time.Time) obj {
	return obj{
		"_meta": obj{"kiro": obj{"messageId": messageID, "source": "steer", "steeringClearedIds": cleared,
			"timestamp": timestamp(at)}},
		"content":       obj{"text": "", "type": "text"},
		"sessionUpdate": "user_message_chunk",
	}
}

// toolInfo 描述一次工具调用。
type toolInfo struct {
	toolUseID  string
	toolCallID string
	title      string
	command    string
	kind       string
}

func (t toolInfo) rawInput(live bool) obj {
	in := obj{"command": t.command, "description": t.title}
	if live {
		in["run_in_background"] = false
	}
	return in
}

func liveToolCall(t toolInfo) obj {
	return obj{
		"_meta": obj{"kiro": obj{"toolOrigin": "default"}}, "kind": t.kind, "rawInput": t.rawInput(true),
		"sessionUpdate": "tool_call", "status": "pending", "title": t.title, "toolCallId": t.toolCallID,
	}
}

func liveToolProgress(t toolInfo) obj {
	return obj{
		"_meta": obj{"kiro": obj{"toolOrigin": "default"}}, "rawInput": t.rawInput(true),
		"sessionUpdate": "tool_call_update", "status": "in_progress", "toolCallId": t.toolCallID,
	}
}

func toolContent(text string) []any {
	return []any{obj{"content": obj{"text": text, "type": "text"}, "type": "content"}}
}

func toolOutputMessage(output string, exitCode int) string {
	return fmt.Sprintf("Output:\n%s\n\nExit Code: %d", output, exitCode)
}

func liveToolDone(t toolInfo, output string, failed bool) obj {
	exitCode, status := 0, "completed"
	if failed {
		exitCode, status = 1, "failed"
	}
	return obj{
		"_meta": obj{"kiro": obj{"toolOrigin": "default"}}, "content": toolContent(output), "rawInput": t.rawInput(true),
		"rawOutput":     obj{"exitCode": exitCode, "message": toolOutputMessage(output, exitCode), "output": output},
		"sessionUpdate": "tool_call_update", "status": status, "title": t.title, "toolCallId": t.toolCallID,
	}
}

// liveToolRejected 是审批被拒绝或取消后的工具结果，形状取自 inferred.json 的 toolCallDenied
// （failureReason 取自 kiro-cli 自带客户端：denied 或 cancelled）。
func liveToolRejected(t toolInfo, reason string) obj {
	return obj{
		"_meta":         obj{"kiro": obj{"failureReason": reason}},
		"sessionUpdate": "tool_call_update", "status": "failed", "toolCallId": t.toolCallID,
	}
}

func storedToolCall(t toolInfo, agentMode, execID string, at time.Time) obj {
	return obj{
		"_meta": obj{"kiro": obj{"agentMode": agentMode, "executionId": execID, "messageId": t.toolUseID + "-call",
			"timestamp": timestamp(at), "toolOrigin": "default", "turnId": execID}},
		"kind": t.kind, "rawInput": t.rawInput(false), "sessionUpdate": "tool_call", "status": "pending",
		"title": t.title, "toolCallId": t.toolCallID,
	}
}

func storedToolResult(t toolInfo, agentMode, execID, status, output, failureReason string, at time.Time) obj {
	kiro := obj{"agentMode": agentMode, "executionId": execID, "messageId": t.toolUseID + "-result",
		"timestamp": timestamp(at), "toolOrigin": "default", "turnId": execID}
	if failureReason != "" {
		kiro["failureReason"] = failureReason
	}
	exitCode := 0
	if status != "completed" {
		exitCode = 1
	}
	return obj{
		"_meta": obj{"kiro": kiro}, "content": toolContent(output), "kind": t.kind,
		"rawOutput": toolOutputMessage(output, exitCode), "sessionUpdate": "tool_call_update",
		"status": status, "title": t.title, "toolCallId": t.toolCallID,
	}
}

// permissionMeta 是审批请求的 `_meta.kiro`（pending_interaction 中重复出现）。
func permissionMeta(t toolInfo, sessionID, askID, cwd, askType string, scopes []string) obj {
	return obj{
		"askId": askID, "askKind": "tool_call_approval", "command": t.command,
		"consent": obj{
			"askType": askType, "capability": "shell", "resource": t.command, "scopes": scopes,
			"triggeringResource": t.command, "workspaceRoot": cwd,
		},
		"consentRound": 1, "requester": obj{"sessionId": sessionID}, "toolId": "run_command",
	}
}

func permissionOptionsValue(opts []PermissionOption) []any {
	list := make([]any, 0, len(opts))
	for _, o := range opts {
		list = append(list, obj{"kind": o.Kind, "name": o.Name, "optionId": o.OptionID})
	}
	return list
}

func requestPermissionParams(t toolInfo, sessionID string, meta obj, opts []PermissionOption) obj {
	return obj{
		"_meta":     obj{"kiro": meta},
		"options":   permissionOptionsValue(opts),
		"sessionId": sessionID,
		"toolCall":  obj{"status": "pending", "title": t.command, "toolCallId": t.toolCallID},
	}
}

func pendingInteraction(t toolInfo, meta obj, opts []PermissionOption) obj {
	options := permissionOptionsValue(opts)
	return infoUpdate(obj{
		"_meta": obj{"kiro": meta}, "consentRound": 1, "interactionType": "tool_approval", "kind": "pending_interaction",
		"options": options,
		"pendingInteraction": obj{"_meta": obj{"kiro": meta}, "interactionType": "tool_approval", "options": options,
			"question": t.command, "toolCallId": t.toolCallID},
		"question": t.command, "toolCallId": t.toolCallID,
	})
}

// interactionResolved 是回复审批之后的确认；一次性允许时 consentOutcome 为 {scope:"invocation", applied:false}（已实测），
// 持久选项为 {scope:"session", applied:true}（推测）。
func interactionResolved(t toolInfo, sessionID, askID, outcome, selected, optionKind string) obj {
	consent := obj{"applied": false, "scope": "invocation"}
	if optionKind == "allow_always" || optionKind == "reject_always" {
		consent = obj{"applied": true, "scope": "session"}
	}
	inner := obj{"_meta": obj{"kiro": obj{"askId": askID, "askKind": "tool_call_approval", "consentOutcome": consent,
		"requester": obj{"sessionId": sessionID}}}}
	resolved := obj{"_meta": inner["_meta"], "outcome": outcome, "toolCallId": t.toolCallID}
	kiro := obj{"_meta": inner["_meta"], "consentRound": 1, "interactionResolved": resolved, "kind": "interaction_resolved",
		"outcome": outcome, "toolCallId": t.toolCallID}
	if selected != "" {
		resolved["selectedOption"] = selected
		kiro["selectedOption"] = selected
	}
	return infoUpdate(kiro)
}

func configOptionUpdate(options []any) obj {
	return obj{"configOptions": options, "sessionUpdate": "config_option_update"}
}

func availableCommandsUpdate() obj {
	return obj{
		"availableCommands": []any{obj{
			"_meta": obj{"kiro": obj{"commandId": "general-task-execution", "originalName": "general-task-execution",
				"resource": obj{"resourceType": "agent", "source": obj{"origin": "bundled"}}, "type": "custom-agent"}},
			"description": "General task execution", "input": obj{"hint": "task"}, "name": "general-task-execution",
		}},
		"sessionUpdate": "available_commands_update",
	}
}

// sessionsChanged 构造 `_kiro/sessions/changed`。
func sessionsChanged(upserted []any, deleted []string) obj {
	if upserted == nil {
		upserted = []any{}
	}
	if deleted == nil {
		deleted = []string{}
	}
	return obj{"deleted": deleted, "upserted": upserted}
}

// presetStores 是 session/new 与 session/load `_meta.kiro` 中的权限预设存储（路径以 ~ 表示家目录）。
func presetStores(cwd string) []any {
	return []any{
		obj{"file": `~\.kiro\settings\permissions.yaml`, "read": obj{"ok": true, "presets": []any{}}, "scope": "user"},
		obj{"file": `~\.kiro\workspace-roots\` + shortHash(cwd) + `\permissions.yaml`, "read": obj{"ok": true, "presets": []any{}},
			"scope": "workspace", "workspaceRoot": cwd},
	}
}

func shortHash(s string) string {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}

// titleFrom 由首条消息生成会话标题（真实 kiro-cli 由模型生成，约 1.5 秒后到达）。
func titleFrom(text string, hasImage bool) string {
	line := strings.TrimSpace(text)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	if line == "" {
		if hasImage {
			return "图片"
		}
		return "新会话"
	}
	r := []rune(line)
	if len(r) > 40 {
		r = r[:40]
	}
	return string(r)
}

// splitChunks 把文本按字符平均拆成 n 段（n 小于 1 时为 1）。
func splitChunks(text string, n int) []string {
	r := []rune(text)
	if n < 1 {
		n = 1
	}
	if n > len(r) && len(r) > 0 {
		n = len(r)
	}
	if len(r) == 0 {
		return []string{""}
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		lo, hi := i*len(r)/n, (i+1)*len(r)/n
		out = append(out, string(r[lo:hi]))
	}
	return out
}

const (
	zeroUUID       = "00000000-0000-4000-8000-000000000000"
	creditsPerTurn = 0.02
	// onePixelPNG 是内置的 1x1 PNG（base64），用于场景中未给出数据的图片。
	onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="
)
