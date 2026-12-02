package adapter

// Feature: prism-plugin-kiro, Property 27: 新建会话仅传明确选择并校验 Cwd
//
// 覆盖：需求 12.5、12.11、12.12、12.13、12.14
//
// 随机生成草稿的选择组合（模型、推理强度、权限、plan.set，操作顺序随机）、应用权限与推理强度的 session/set_config_option 是否失败、
// 以及各种 Cwd（有效目录及其带空白、带 `.` 的写法，空、只有空白、相对路径、不存在的目录、文件），分别经 startDraftWithMessage 与
// startSessionWithMessage 新建会话。
//   - `session/new` 以草稿或请求的 Cwd 发起，且 `_meta.kiro` 只含用户明确选择的 modeId 与 modelId（从不传 effortLevel；没有选择时
//     不带 _meta）；
//   - 草稿选择了权限时，在 session/new 之后、首个 prompt 之前恰好一次 configId 为 autopilot 的 set_config_option，未选择时不调用；
//     调用失败时不发 prompt、返回中文错误、并关闭该会话；
//   - 草稿选择了推理强度时，仅当新会话的 configOptions 有 effortLevel 且含所选取值才在首个 prompt 之前恰好一次应用，不支持或调用失败
//     都不阻止首条消息发出；
//   - Cwd 为空、不是绝对路径或目录不存在时返回中文错误，不调用 session/new。

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propCNewCat 是 draftTestEffortScenario 经 draftTestEffortSonnet 送出的 Option_Catalog：当前模型为 claude-sonnet-4.5
// （支持 low、medium、high），另有 haiku 与 auto，权限为 on 与 off，模式为 Fake 默认的七个。
var propCNewCat = propCCat{
	primed: true, hasModel: true, models: []string{"auto", "claude-sonnet-4.5", "claude-haiku-4.5"}, curModel: "claude-sonnet-4.5",
	hasEffort: true, efforts: []string{"low", "medium", "high"},
	hasAutopilot: true, autopilot: []string{"on", "off"},
	modes: []string{"vibe", "spec", "quick-spec", "bug-fix", "plan", "autonomous", "semantic_reviewer"}, curMode: "vibe",
}

type propCNewCase struct {
	viaDraft   bool
	ops        []propCDraftOp
	failPerm   bool
	failEffort bool
	cwdKind    string // dir、padded、dotted、empty、blank、relative、missing、file
}

func propCGenNew(r *rand.Rand) propCNewCase {
	c := propCNewCase{
		viaDraft:   r.Intn(4) > 0,
		failPerm:   r.Intn(4) == 0,
		failEffort: r.Intn(3) == 0,
		cwdKind:    propCPick(r, []string{"dir", "dir", "dir", "padded", "dotted", "empty", "blank", "relative", "relative_existing", "missing", "file"}),
	}
	if c.viaDraft {
		if r.Intn(2) == 0 {
			c.ops = append(c.ops, propCDraftOp{actionModelSwitch, map[string]any{"option_id": propCPick(r, propCNewCat.models)}})
		}
		if r.Intn(2) == 0 {
			c.ops = append(c.ops, propCDraftOp{actionReasoningSwitch, map[string]any{"option_id": propCPick(r, propCNewCat.efforts)}})
		}
		if r.Intn(2) == 0 {
			c.ops = append(c.ops, propCDraftOp{actionPermissionSwitch, map[string]any{"option_id": propCPick(r, propCNewCat.autopilot)}})
		}
		if r.Intn(2) == 0 {
			c.ops = append(c.ops, propCDraftOp{actionPlanSet, map[string]any{"enabled": r.Intn(2) == 0}})
		}
		r.Shuffle(len(c.ops), func(i, j int) { c.ops[i], c.ops[j] = c.ops[j], c.ops[i] })
	}
	return c
}

// propCNewCwd 返回 kind 对应的 Cwd 原文，以及它是否有效、有效时新建会话应使用的目录。
func propCNewCwd(t *testing.T, kind string) (raw string, valid bool, want string) {
	t.Helper()
	dir := t.TempDir()
	switch kind {
	case "dir":
		return dir, true, filepath.Clean(dir)
	case "padded":
		return " \t" + dir + "  ", true, filepath.Clean(dir)
	case "dotted":
		return dir + string(filepath.Separator) + "." + string(filepath.Separator), true, filepath.Clean(dir)
	case "empty":
		return "", false, ""
	case "blank":
		return " \t ", false, ""
	case "relative":
		return filepath.Join("relative", "dir"), false, ""
	case "relative_existing":
		// 测试的工作目录（包目录）存在，但相对路径不被接受。
		return ".", false, ""
	case "missing":
		return filepath.Join(dir, "missing"), false, ""
	}
	file := filepath.Join(dir, "not-a-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("写入测试文件失败：%v", err)
	}
	return file, false, ""
}

func TestPropCDraftNewSessionExplicitOnly(t *testing.T) {
	propCCheck(t, 1027, func(t *testing.T, r *rand.Rand) {
		c := propCGenNew(r)
		sc := draftTestEffortScenario()
		if c.failPerm {
			sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionSetConfigOption, Times: 1,
				Match: map[string]json.RawMessage{"configId": json.RawMessage(`"autopilot"`)}, Error: &fakeacp.ErrorSpec{Code: -32603, Message: "设置失败"}})
		}
		if c.failEffort {
			sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionSetConfigOption, Times: 1,
				Match: map[string]json.RawMessage{"configId": json.RawMessage(`"effortLevel"`)}, Error: &fakeacp.ErrorSpec{Code: -32603, Message: "设置失败"}})
		}
		h := harnessNew(t, sc)
		draftTestPrimeCatalog(t, h, draftTestEffortSonnet)
		rawCwd, validCwd, wantCwd := propCNewCwd(t, c.cwdKind)

		// 在草稿中做出选择，并预测草稿的选择。
		var sel controlSelection
		draftID := fmt.Sprintf("draft_propc_new_%d", r.Int63())
		if c.viaDraft {
			draftTestOpen(t, h, draftID, strings.TrimSpace(rawCwd))
			for _, op := range c.ops {
				next, valid := propCDraftApply(propCNewCat, sel, op)
				_, err := draftTestControl(h, draftID, op.action, op.target)
				if valid != (err == nil) {
					t.Fatalf("%s %v：目标可用=%v 时 controlDraft 的结果应与之一致，实际错误为 %v", op.action, op.target, valid, err)
				}
				sel = next
			}
		}

		mark := h.mark()
		msg := harnessMessage("属性测试：新建会话")
		var (
			res pluginbridge.StartSessionWithMessageResult
			err error
		)
		if c.viaDraft {
			res, err = draftTestStartDraft(h, draftID, rawCwd, msg)
		} else {
			res, err = draftTestStartSession(h, rawCwd, msg)
		}

		// Cwd 无效：中文错误，不调用 session/new（也不发其他请求）。
		if !validCwd {
			if err == nil || !strings.HasPrefix(err.Error(), "参数错误") || !propCHasHan(err.Error()) || isDraftStale(err) {
				t.Fatalf("Cwd %q（%s）无效时应返回中文的参数错误，实际为 %v", rawCwd, c.cwdKind, err)
			}
			if reqs := h.requestsSince(mark); len(reqs) > 0 {
				t.Fatalf("Cwd 无效时不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
			}
			return
		}

		news := draftTestNews(h, mark)
		if len(news) != 1 {
			t.Fatalf("应恰好调用一次 session/new，实际 %d 次（错误 %v）", len(news), err)
		}
		gotCwd, meta := draftTestNewParams(t, news[0])
		if gotCwd != wantCwd {
			t.Fatalf("session/new 应以 Cwd %q 发起，实际为 %q", wantCwd, gotCwd)
		}
		wantMeta := map[string]any{}
		if sel.Mode != "" {
			wantMeta["modeId"] = sel.Mode
		}
		if sel.Model != "" {
			wantMeta["modelId"] = sel.Model
		}
		if len(meta) != len(wantMeta) {
			t.Fatalf("_meta.kiro 应只含明确选择的 %v（从不含 effortLevel），实际为 %v（选择 %+v）", wantMeta, meta, sel)
		}
		for k, v := range wantMeta {
			if meta[k] != v {
				t.Fatalf("_meta.kiro.%s 应为 %v，实际为 %v", k, v, meta[k])
			}
		}

		opened := draftTestOpened(h, mark)
		if len(opened) != 1 {
			t.Fatalf("应新建一个会话，实际为 %v", opened)
		}
		sid := opened[0]
		configs := h.callsFor(kiro.MethodSessionSetConfigOption, sid)
		prompts := h.callsFor(kiro.MethodSessionPrompt, sid)
		var perm, effort int
		for _, rec := range configs {
			id, value := draftTestConfig(t, rec)
			switch {
			case id == kiro.ConfigIDAutopilot && value == sel.Autopilot && sel.Autopilot != "":
				perm++
			case id == kiro.ConfigIDEffortLevel && value == sel.EffortLevel && sel.EffortLevel != "":
				effort++
			default:
				t.Fatalf("不应调用 set_config_option（configId=%s，value=%s）：草稿选择为 %+v", id, value, sel)
			}
			if len(prompts) > 0 && rec.Seq > prompts[0].Seq {
				t.Fatalf("set_config_option（%s）应在首个 prompt 之前", id)
			}
		}
		wantPerm := 0
		if sel.Autopilot != "" {
			wantPerm = 1
		}
		// 新会话默认使用 auto（没有推理强度）；只有明确选择了支持所选取值的模型时才应用推理强度。
		wantEffort := 0
		if sel.EffortLevel != "" && sel.Model == "claude-sonnet-4.5" {
			wantEffort = 1
		}
		if perm != wantPerm || effort != wantEffort {
			t.Fatalf("应调用 autopilot %d 次、effortLevel %d 次，实际 %d 次与 %d 次（草稿选择 %+v，调用 %d 次）", wantPerm, wantEffort, perm, effort, sel, len(configs))
		}

		if c.failPerm && sel.Autopilot != "" {
			// 权限应用失败：不发 prompt，返回中文错误，关闭会话。
			if err == nil || isDraftStale(err) || !propCHasHan(err.Error()) {
				t.Fatalf("权限应用失败时应返回中文错误，实际为 %v", err)
			}
			if len(prompts) != 0 {
				t.Fatalf("权限应用失败时不应发送首条消息，实际发出 %d 次 session/prompt", len(prompts))
			}
			draftTestReleased(t, h, sid)
			return
		}
		if err != nil {
			t.Fatalf("新建会话应成功（推理强度应用失败也不阻止首条消息），实际为 %v", err)
		}
		if len(prompts) != 1 {
			t.Fatalf("应发送一次首条消息，实际 %d 次 session/prompt", len(prompts))
		}
		turn := draftTestVisible(t, h, res, wantCwd)
		h.waitTurn(turn)
		draftTestReleased(t, h, res.Session.NativeSessionID)
	})
}
