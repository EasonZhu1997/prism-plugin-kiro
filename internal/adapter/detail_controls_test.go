package adapter

// 本文件测试 detail.go 中不依赖装置的部分（任务 26.1）：catalogControls、catalogSelection、planModeControl、
// planModeTarget 与 approvalView，以及它们的输出经 Hub 0.1.24 规整后不丢字段。测试辅助以 detailTest 开头；按 Hub 规则
// 规整与合并缓存（base）的辅助也在本文件，detail_read_test.go 与 detail_hub_cache_test.go 共用。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// detailTestModes 返回由 ids 组成的模式目录（名称取 id）。
func detailTestModes(ids ...string) []kiro.SessionMode {
	out := make([]kiro.SessionMode, 0, len(ids))
	for _, id := range ids {
		out = append(out, kiro.SessionMode{ID: id, Name: id})
	}
	return out
}

// detailTestKiroModes 是 Kiro CLI 3.7.0 实测的模式目录（docs/CONTRACT.md）。
var detailTestKiroModes = []string{"vibe", "spec", "quick-spec", "bug-fix", "plan", "autonomous", "semantic_reviewer"}

// detailTestOption 返回配置项：values 为 "值" 或 "值=名称"。
func detailTestOption(id, current string, values ...string) *kiro.ConfigOption {
	o := &kiro.ConfigOption{ID: id, CurrentValue: current, Type: "select"}
	for _, v := range values {
		value, name, _ := strings.Cut(v, "=")
		o.Options = append(o.Options, kiro.ConfigOptionValue{Value: value, Name: name})
	}
	return o
}

// detailTestFullCatalog 返回各类配置项都有的目录：模式含 vibe、spec、quick-spec 与 plan，当前为 quick-spec。
func detailTestFullCatalog() kiro.OptionCatalog {
	return kiro.OptionCatalog{
		Modes:       detailTestModes("vibe", "spec", "quick-spec", "plan"),
		CurrentMode: "quick-spec",
		Model:       detailTestOption("model", "claude-sonnet-4.5", "auto=auto", "claude-sonnet-4.5=Claude Sonnet 4.5", "glm-5"),
		EffortLevel: detailTestOption("effortLevel", "high", "low=Low", "medium=Medium", "high=High"),
		Autopilot:   detailTestOption("autopilot", "off", "on=Autopilot", "off=Supervised"),
	}
}

// detailTestChoice 是期望的选项：{id, label, target: {option_id}}，option 为 true 时另有 available。
func detailTestChoice(value, label string, option bool) map[string]any {
	c := map[string]any{"id": value, "label": label, "target": map[string]any{"option_id": value}}
	if option {
		c["available"] = true
	}
	return c
}

// detailTestIDs 返回列表中每项的 id。
func detailTestIDs(list []map[string]any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		id, _ := item["id"].(string)
		out = append(out, id)
	}
	return out
}

// detailTestPlanAction 返回期望的 plan.set 动作。
func detailTestPlanAction(target bool) map[string]any {
	label := "切换到 Spec 模式"
	if !target {
		label = "切换到 Vibe 模式"
	}
	return map[string]any{"id": "plan.set", "label": label, "available": true, "target": map[string]any{"enabled": target}}
}

// 覆盖：需求 18.2（只填写 Kiro CLI 报告过的当前模型、推理强度、模式与权限）、需求 18.3（model_options 与
// reasoning_options 取自 Option_Catalog，带切换动作）、需求 18.15（权限选项、标签与 permission.switch）、需求 18.4
// （当前为 quick-spec 时 plan_mode.enabled 为 true）
func TestDetailCatalogControlsFields(t *testing.T) {
	cat := detailTestFullCatalog()
	sel := catalogSelection(cat)
	if want := (controlSelection{Model: "claude-sonnet-4.5", EffortLevel: "high", Autopilot: "off", Mode: "quick-spec"}); sel != want {
		t.Fatalf("catalogSelection = %+v，应为 %+v", sel, want)
	}
	fields, actions := catalogControls(cat, sel)
	want := map[string]any{
		"model_options": []map[string]any{
			detailTestChoice("auto", "auto", true),
			detailTestChoice("claude-sonnet-4.5", "Claude Sonnet 4.5", true),
			detailTestChoice("glm-5", "glm-5", true), // 没有名称时用配置值
		},
		"current_model": detailTestChoice("claude-sonnet-4.5", "Claude Sonnet 4.5", false),
		"reasoning_options": []map[string]any{
			detailTestChoice("low", "Low", true), detailTestChoice("medium", "Medium", true), detailTestChoice("high", "High", true),
		},
		"current_reasoning": detailTestChoice("high", "High", false),
		"permission_options": []map[string]any{
			detailTestChoice("on", "自动执行（Autopilot）", true), detailTestChoice("off", "修改前请求审批（Supervised）", true),
		},
		"current_permission": detailTestChoice("off", "修改前请求审批（Supervised）", false),
		"plan_mode":          map[string]any{"enabled": true, "available": true, "actions": []map[string]any{detailTestPlanAction(false)}},
	}
	if !reflect.DeepEqual(fields, want) {
		t.Errorf("catalogControls 的字段 = %#v\n应为 %#v", fields, want)
	}
	wantActions := []map[string]any{
		{"id": "model.switch", "label": "切换模型", "available": true},
		{"id": "reasoning.switch", "label": "切换推理强度", "available": true},
		{"id": "permission.switch", "label": "切换权限", "available": true},
	}
	if !reflect.DeepEqual(actions, wantActions) {
		t.Errorf("catalogControls 的动作 = %#v，应为 %#v", actions, wantActions)
	}

	// 草稿没有任何选择：不显示当前值，plan_mode.enabled 为 false，选项与动作照常给出（需求 12.1）。
	fields, actions = catalogControls(cat, controlSelection{})
	for _, key := range []string{"current_model", "current_reasoning", "current_permission"} {
		if _, ok := fields[key]; ok {
			t.Errorf("没有选择时不应给出 %s：%#v", key, fields[key])
		}
	}
	if plan, _ := fields["plan_mode"].(map[string]any); plan["enabled"] != false || !reflect.DeepEqual(plan["actions"], []map[string]any{detailTestPlanAction(true)}) {
		t.Errorf("没有选择模式时 plan_mode 应为 enabled=false 并提供 plan.set(true)，实际为 %#v", fields["plan_mode"])
	}
	if len(actions) != 3 || len(fields["model_options"].([]map[string]any)) != 3 {
		t.Errorf("没有选择时选项与动作应照常给出，实际动作 %v", detailTestIDs(actions))
	}
}

// 覆盖：需求 18.3（没有 configId 为 model 或 effortLevel 的配置项时省略当前值、选项与切换动作；3.7.0 没有 effortLevel）、
// 需求 18.16（没有 Autopilot_Setting 时省略 current_permission、permission_options 与 permission.switch）、需求 18.13
// （没有 spec 与 quick-spec 时省略 plan_mode）、需求 12.2（尚无任何目录时省略全部选项）
func TestDetailCatalogControlsOmitsMissing(t *testing.T) {
	full := detailTestFullCatalog()
	cases := []struct {
		name        string
		cat         kiro.OptionCatalog
		sel         *controlSelection // nil 时取 catalogSelection(cat)
		wantKeys    []string
		wantActions []string
	}{
		{name: "零值目录", cat: kiro.OptionCatalog{}},
		{
			name: "Kiro CLI 3.7.0：没有 effortLevel",
			cat: func() kiro.OptionCatalog {
				c := full
				c.EffortLevel = nil
				return c
			}(),
			wantKeys:    []string{"current_model", "current_permission", "model_options", "permission_options", "plan_mode"},
			wantActions: []string{"model.switch", "permission.switch"},
		},
		{
			name: "没有模型配置项",
			cat: func() kiro.OptionCatalog {
				c := full
				c.Model = nil
				return c
			}(),
			wantKeys:    []string{"current_permission", "current_reasoning", "permission_options", "plan_mode", "reasoning_options"},
			wantActions: []string{"reasoning.switch", "permission.switch"},
		},
		{
			name: "没有 Autopilot_Setting",
			cat: func() kiro.OptionCatalog {
				c := full
				c.Autopilot = nil
				return c
			}(),
			wantKeys:    []string{"current_model", "current_reasoning", "model_options", "plan_mode", "reasoning_options"},
			wantActions: []string{"model.switch", "reasoning.switch"},
		},
		{
			name:     "没有 spec 与 quick-spec",
			cat:      kiro.OptionCatalog{Modes: detailTestModes("vibe", "plan"), CurrentMode: "vibe"},
			wantKeys: nil,
		},
		{
			name:     "配置项没有可选值：只给出 Kiro 报告的当前值，不提供切换",
			cat:      kiro.OptionCatalog{Model: detailTestOption("model", "auto")},
			wantKeys: []string{"current_model"},
		},
		{
			name:        "当前值为空：省略当前值，保留选项与切换",
			cat:         kiro.OptionCatalog{Autopilot: detailTestOption("autopilot", "", "on", "off")},
			wantKeys:    []string{"permission_options"},
			wantActions: []string{"permission.switch"},
		},
		{
			name:        "草稿只选择了模型",
			cat:         full,
			sel:         &controlSelection{Model: "glm-5"},
			wantKeys:    []string{"current_model", "model_options", "permission_options", "plan_mode", "reasoning_options"},
			wantActions: []string{"model.switch", "reasoning.switch", "permission.switch"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sel := catalogSelection(c.cat)
			if c.sel != nil {
				sel = *c.sel
			}
			fields, actions := catalogControls(c.cat, sel)
			if fields == nil || actions == nil {
				t.Fatalf("fields 与 actions 应为非 nil 的空值，实际为 %#v、%#v", fields, actions)
			}
			if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, c.wantKeys) {
				t.Errorf("字段 = %v，应为 %v", got, c.wantKeys)
			}
			if got := detailTestIDs(actions); !slices.Equal(got, c.wantActions) {
				t.Errorf("动作 = %v，应为 %v", got, c.wantActions)
			}
		})
	}

	// 选项跳过空值与重复值（Hub 同样会丢弃它们），保持 Kiro 公布的顺序。
	fields, _ := catalogControls(kiro.OptionCatalog{Model: detailTestOption("model", "", "", "b=B", "a", "b=重复")}, controlSelection{})
	if want := []map[string]any{detailTestChoice("b", "B", true), detailTestChoice("a", "a", true)}; !reflect.DeepEqual(fields["model_options"], want) {
		t.Errorf("model_options = %#v，应为 %#v", fields["model_options"], want)
	}
}

// 覆盖：需求 18.15（permission_options 来自 id 为 autopilot 的配置项：on 为“自动执行（Autopilot）”，off 为“修改前请求
// 审批（Supervised）”，其他取值用 Kiro 给出的名称；每项的 target.option_id 为配置值；current_permission 取 currentValue）
func TestDetailPermissionOptions(t *testing.T) {
	if permissionLabelOn != "自动执行（Autopilot）" || permissionLabelOff != "修改前请求审批（Supervised）" {
		t.Fatalf("权限标签与需求 18.15 不符：%q、%q", permissionLabelOn, permissionLabelOff)
	}
	cat := kiro.OptionCatalog{Autopilot: detailTestOption("autopilot", "ask", "on=Autopilot", "off=Supervised", "ask=Ask first", "auto-edit")}
	fields, actions := catalogControls(cat, catalogSelection(cat))
	want := []map[string]any{
		detailTestChoice("on", permissionLabelOn, true),
		detailTestChoice("off", permissionLabelOff, true),
		detailTestChoice("ask", "Ask first", true),
		detailTestChoice("auto-edit", "auto-edit", true),
	}
	if !reflect.DeepEqual(fields["permission_options"], want) {
		t.Errorf("permission_options = %#v，应为 %#v", fields["permission_options"], want)
	}
	if want := detailTestChoice("ask", "Ask first", false); !reflect.DeepEqual(fields["current_permission"], want) {
		t.Errorf("current_permission = %#v，应为 %#v", fields["current_permission"], want)
	}
	if got := detailTestIDs(actions); !slices.Equal(got, []string{"permission.switch"}) {
		t.Errorf("动作 = %v，应只有 permission.switch", got)
	}

	// 当前值不在选项中时仍按 Kiro 的报告给出，on 与 off 的标签仍用固定中文。
	cat = kiro.OptionCatalog{Autopilot: detailTestOption("autopilot", "on", "off=Supervised")}
	fields, _ = catalogControls(cat, catalogSelection(cat))
	if want := detailTestChoice("on", permissionLabelOn, false); !reflect.DeepEqual(fields["current_permission"], want) {
		t.Errorf("current_permission = %#v，应为 %#v", fields["current_permission"], want)
	}
}

// 覆盖：需求 18.4（当前模式为 spec 或 quick-spec 时 enabled 为 true，为 vibe、plan、bug-fix、autonomous、agent 资源提供的
// 其他模式时为 false）、需求 18.13（模式目录既无 spec 也无 quick-spec 时省略 plan_mode）、需求 18.14（至多一个 plan.set：
// enabled 为 false 时 target.enabled 为 true；enabled 为 true 且公布了 vibe 时为 false；未公布 vibe 时不提供）
func TestDetailPlanModeControl(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name    string
		modes   []string
		current string
		wantOK  bool
		enabled bool
		target  *bool // 期望的 plan.set target.enabled；nil 表示不提供 plan.set
	}{
		{"3.7.0 目录，当前 vibe", detailTestKiroModes, "vibe", true, false, &yes},
		{"3.7.0 目录，当前 spec", detailTestKiroModes, "spec", true, true, &no},
		{"3.7.0 目录，当前 quick-spec", detailTestKiroModes, "quick-spec", true, true, &no},
		{"3.7.0 目录，当前 plan", detailTestKiroModes, "plan", true, false, &yes},
		{"3.7.0 目录，当前 bug-fix", detailTestKiroModes, "bug-fix", true, false, &yes},
		{"3.7.0 目录，当前 autonomous", detailTestKiroModes, "autonomous", true, false, &yes},
		{"3.7.0 目录，当前为 agent 资源提供的模式", detailTestKiroModes, "semantic_reviewer", true, false, &yes},
		{"当前为目录外的模式", detailTestKiroModes, "my-custom-agent", true, false, &yes},
		{"当前模式未知", detailTestKiroModes, "", true, false, &yes},
		{"只有 spec，当前 vibe", []string{"vibe", "spec"}, "vibe", true, false, &yes},
		{"只有 quick-spec，当前 quick-spec", []string{"vibe", "quick-spec"}, "quick-spec", true, true, &no},
		{"没有 vibe，当前 spec：不提供 plan.set", []string{"spec", "quick-spec", "plan"}, "spec", true, true, nil},
		{"没有 vibe，当前 plan", []string{"spec", "plan"}, "plan", true, false, &yes},
		{"没有 spec 与 quick-spec", []string{"vibe", "plan", "bug-fix"}, "vibe", false, false, nil},
		{"空目录", nil, "", false, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			control, ok := planModeControl(kiro.OptionCatalog{Modes: detailTestModes(c.modes...), CurrentMode: c.current}, c.current)
			if ok != c.wantOK {
				t.Fatalf("ok = %v，应为 %v（%#v）", ok, c.wantOK, control)
			}
			if !ok {
				if control != nil {
					t.Errorf("省略 plan_mode 时 control 应为 nil，实际为 %#v", control)
				}
				return
			}
			actions := []map[string]any{}
			if c.target != nil {
				actions = append(actions, detailTestPlanAction(*c.target))
			}
			want := map[string]any{"enabled": c.enabled, "available": true, "actions": actions}
			if !reflect.DeepEqual(control, want) {
				t.Errorf("plan_mode = %#v，应为 %#v", control, want)
			}
		})
	}
}

// 覆盖：需求 18.8 与 12.3（plan.set 的 target.enabled 为 true 时映射为 quick-spec，未公布 quick-spec 时为 spec；为 false 时
// 映射为 vibe；目录中没有对应模式时 ok 为 false）
func TestDetailPlanModeTarget(t *testing.T) {
	cases := []struct {
		modes             []string
		enableID, disable string // 空串表示 ok 为 false
	}{
		{detailTestKiroModes, "quick-spec", "vibe"},
		{[]string{"vibe", "spec"}, "spec", "vibe"},
		{[]string{"spec", "quick-spec"}, "quick-spec", ""},
		{[]string{"spec"}, "spec", ""},
		{[]string{"vibe", "plan"}, "", "vibe"},
		{nil, "", ""},
	}
	for _, c := range cases {
		cat := kiro.OptionCatalog{Modes: detailTestModes(c.modes...)}
		for _, enabled := range []bool{true, false} {
			want := c.disable
			if enabled {
				want = c.enableID
			}
			got, ok := planModeTarget(cat, enabled)
			if got != want || ok != (want != "") {
				t.Errorf("planModeTarget(%v, %v) = (%q, %v)，应为 (%q, %v)", c.modes, enabled, got, ok, want, want != "")
			}
		}
	}
}

// detailTestApproval 返回 Kiro CLI 实测形状的审批：四个 Permission_Option，命令文本与 agent 写的说明不同。
func detailTestApproval() kiro.Approval {
	return kiro.Approval{
		ApprovalRequest: kiro.ApprovalRequest{
			RequestID: "perm-1",
			SessionID: "sess_detail",
			ToolCall:  kiro.ApprovalToolCall{ToolCallID: "run_command_1", Title: "echo hello > a.txt", Status: "pending"},
			Options: []kiro.PermissionOption{
				{OptionID: "accept", Name: "Allow", Kind: kiro.PermissionAllowOnce},
				{OptionID: "always-accept", Name: "Always allow", Kind: kiro.PermissionAllowAlways},
				{OptionID: "reject", Name: "Deny", Kind: kiro.PermissionRejectOnce},
				{OptionID: "always-reject", Name: "Always deny", Kind: kiro.PermissionRejectAlways},
			},
			ToolID:  "run_command",
			Command: "echo hello > a.txt",
		},
		RunID:      "run-1",
		ToolTitle:  "写入 a.txt",
		ToolKind:   "execute",
		ReceivedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

// 覆盖：需求 16.1（approval 含唯一的 approval_request_id、工具标题、说明与动作）、需求 16.2（动作只来自 Permission_Option：
// id 为 optionId，label 为 name）、需求 16.3（待处理审批在 Detail_Snapshot 中的形状）
func TestDetailApprovalView(t *testing.T) {
	ap := detailTestApproval()
	want := map[string]any{
		"active":              true,
		"approval_request_id": "perm-1",
		"title":               "写入 a.txt",
		"description":         "echo hello > a.txt",
		"created_at":          ap.ReceivedAt.UnixMilli(),
		"actions": []map[string]any{
			{"id": "accept", "label": "Allow", "available": true, "style": "primary"},
			{"id": "always-accept", "label": "Always allow", "available": true},
			{"id": "reject", "label": "Deny", "available": true, "style": "danger"},
			{"id": "always-reject", "label": "Always deny", "available": true, "style": "danger"},
		},
	}
	if got := approvalView(ap); !reflect.DeepEqual(got, want) {
		t.Errorf("approvalView = %#v\n应为 %#v", got, want)
	}

	// 还没有 agent 写的说明、没有 _meta.kiro.command、选项没有名称、时间未知时的取值。
	ap = kiro.Approval{ApprovalRequest: kiro.ApprovalRequest{
		RequestID: "perm-2",
		ToolCall:  kiro.ApprovalToolCall{Title: "ls -la"},
		Options:   []kiro.PermissionOption{{OptionID: "ok", Kind: "custom"}},
	}}
	want = map[string]any{
		"active":              true,
		"approval_request_id": "perm-2",
		"title":               "Kiro 请求执行工具操作",
		"description":         "ls -la",
		"actions":             []map[string]any{{"id": "ok", "label": "ok", "available": true}},
	}
	if got := approvalView(ap); !reflect.DeepEqual(got, want) {
		t.Errorf("approvalView = %#v\n应为 %#v", got, want)
	}

	// 过长的标题与命令按字符截断并标注（单行事件必须小于 2 MiB）。
	ap = kiro.Approval{ApprovalRequest: kiro.ApprovalRequest{RequestID: "perm-3", Command: strings.Repeat("命", 5000)}, ToolTitle: strings.Repeat("题", 300)}
	view := approvalView(ap)
	for key, limit := range map[string]int{"title": detailApprovalTitleRunes, "description": detailApprovalTextRunes} {
		text, _ := view[key].(string)
		if !strings.HasSuffix(text, "内容过长，已截断）") || utf8.RuneCountInString(strings.TrimSuffix(text, detailTruncatedNote)) != limit {
			t.Errorf("%s 应截断到 %d 个字符并标注，实际 %d 个字符：%q", key, limit, utf8.RuneCountInString(text), truncateText(text, 12))
		}
	}
	if actions, _ := view["actions"].([]map[string]any); actions == nil || len(actions) != 0 {
		t.Errorf("没有 Permission_Option 时 actions 应为空列表，实际为 %#v", view["actions"])
	}
}

// 覆盖：需求 18.1–18.4、18.15、16.3（catalogControls 与 approvalView 的字段经 PluginBridge 线编码与 Hub 0.1.24 的规整
// 后原样保留：选项与当前值的 id、label、target，plan_mode 的 plan.set，approval 的动作与样式）
func TestDetailHubCanonicalShapes(t *testing.T) {
	cat := detailTestFullCatalog()
	fields, actions := catalogControls(cat, catalogSelection(cat))
	ap := detailTestApproval()
	live := map[string]any{
		"plugin_id":      PluginID,
		"title":          "详情测试",
		"cwd":            "/workspace/detail",
		"primary_action": detailPrimaryApproval,
		"actions":        actions,
		"approval":       approvalView(ap),
		"run": map[string]any{
			"status": statusWaitingApproval, "interruptible": true, "approval_blocked": true,
			"approval_request_id": ap.RequestID, "primary_action": detailPrimaryApproval,
		},
	}
	maps.Copy(live, fields)
	got := detailTestCheckHub(t, live)
	if plan, _ := got["plan_mode"].(map[string]any); plan == nil || plan["enabled"] != true {
		t.Errorf("线编码后的 plan_mode 不正确：%#v", got["plan_mode"])
	}
}

// ---- 按 Hub 0.1.24 的规则规整（internal/bridge/detail_snapshot.go）----

// detailTestHubDropped 是 Hub 有意不保留、但设计文档列出的字段（顶层 status 与 run.active），不参与比较。
var detailTestHubDropped = map[string]bool{"detail.status": true, "detail.run.active": true}

// detailTestPrismConversationID 是测试中 Hub 的 Prism 会话 ID：Hub 组装详情时放在 base 中（设计决定 D14）。
const detailTestPrismConversationID = "conv_prism_test"

// detailTestHubBase 返回 Hub 没有缓存详情时的 base 中与本插件有关的键：Prism 会话 ID 与 plugin_id（query_remote.go 的
// detailSnapshotEnvelope 与 live_detail_emit.go 的 buildLiveConversationDetailSnapshot 都先把它们写入 base）。
func detailTestHubBase() map[string]any {
	return map[string]any{"conversation_id": detailTestPrismConversationID, "plugin_id": PluginID}
}

// detailTestCheckHub 把 snap 经 PluginBridge 线编码（bridgeserver.MarshalWire）后解码：先确认线编码没有改写任何键（与
// json.Marshal 的结果逐字节相同），再按 Hub 的 canonicalDetailSnapshot 与 detailTestHubBase 合并（Hub 没有缓存详情时），断言
// 合并结果的 conversation_id 为 Prism 会话 ID（设计决定 D14），插件给出的每个字段都被原样保留（Hub 只会补默认值）。返回解码
// 后的详情，即 Hub 从插件 stdout 读到的内容。
func detailTestCheckHub(t *testing.T, snap map[string]any) map[string]any {
	t.Helper()
	wire, err := bridgeserver.MarshalWire(snap)
	if err != nil {
		t.Fatalf("Detail_Snapshot 无法线编码：%v", err)
	}
	plain, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("Detail_Snapshot 无法编码为 JSON：%v", err)
	}
	if !bytes.Equal(wire, plain) {
		t.Errorf("线编码改写了 Detail_Snapshot 的键：\n线编码 %s\nJSON   %s", wire, plain)
	}
	var decoded map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("解码线编码的 Detail_Snapshot 失败：%v", err)
	}
	canonical, _ := detailTestJSONRoundTrip(t, detailTestHubCanonical(detailTestHubBase(), decoded)).(map[string]any)
	if canonical["conversation_id"] != detailTestPrismConversationID {
		t.Errorf("Hub 合并后的 conversation_id 应为 Prism 会话 ID %s（设计决定 D14），实际为 %#v", detailTestPrismConversationID, canonical["conversation_id"])
	}
	detailTestSubset(t, "detail", decoded, canonical)
	return decoded
}

func detailTestJSONRoundTrip(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("解码失败：%v", err)
	}
	return out
}

// detailTestSubset 断言 got 中的每个值都原样出现在 canonical 的同一位置：对象逐键、数组逐项（长度必须相同）比较。
func detailTestSubset(t *testing.T, path string, got, canonical any) {
	t.Helper()
	if detailTestHubDropped[path] {
		return
	}
	switch g := got.(type) {
	case map[string]any:
		c, ok := canonical.(map[string]any)
		if !ok {
			t.Errorf("%s：Hub 规整后不是对象：%#v", path, canonical)
			return
		}
		for _, key := range slices.Sorted(maps.Keys(g)) {
			sub := path + "." + key
			cv, exists := c[key]
			if !exists && !detailTestHubDropped[sub] {
				t.Errorf("%s：Hub 规整时丢弃了该字段（值为 %#v）", sub, g[key])
				continue
			}
			detailTestSubset(t, sub, g[key], cv)
		}
	case []any:
		c, ok := canonical.([]any)
		if !ok || len(c) != len(g) {
			t.Errorf("%s：Hub 规整后为 %#v，插件给出的是 %#v", path, canonical, got)
			return
		}
		for i := range g {
			detailTestSubset(t, fmt.Sprintf("%s[%d]", path, i), g[i], c[i])
		}
	default:
		if !reflect.DeepEqual(got, canonical) {
			t.Errorf("%s：Hub 规整后为 %#v，插件给出的是 %#v", path, canonical, got)
		}
	}
}

// detailTestHubCanonical 按 Hub 0.1.24 的 canonicalDetailSnapshot 合并 base（Hub 缓存的详情，加上它写入的 Prism 会话 ID 与
// plugin_id，见 detailTestHubBase）与插件给出的 live（线编码解码后的详情），只规整本插件会给出的字段：
//   - conversation_id、plugin_id、title 与 cwd 取 firstNonEmpty(live, base)（设计决定 D14：插件不填 conversation_id，取 base
//     中的 Prism 会话 ID）；title 再按 canonicalConversationTitle 去掉等于会话 ID、以 remote: 或 conv_ 开头的标题。
//   - run 按 mergedDetailMap 合并（live 的键覆盖 base 的键，live 省略的键沿用 base）后规整；approval、actions、plan_mode、
//     current_* 与 *_options 在 live 有该键（包括 null 与空列表）时取 live 的值，否则取 base 的值（fallbackCanonical*）。
//   - primary_action 取 firstNonEmpty(live, 合并后的 run)；updated_at 取 live 中非零的值，否则取 base 的值。
func detailTestHubCanonical(base, live map[string]any) map[string]any {
	pick := func(key string) any {
		if v, ok := live[key]; ok {
			return v
		}
		return base[key]
	}
	merged := maps.Clone(detailTestMap(base["run"]))
	maps.Copy(merged, detailTestMap(live["run"]))
	run := detailTestHubRun(merged)
	var approval any
	if a := detailTestHubApproval(pick("approval")); a != nil {
		approval = a
		run["status"] = "waiting_approval"
		run["approval_blocked"] = true
		run["approval_request_id"] = detailTestFirst(detailTestStr(a["approval_request_id"]), detailTestStr(run["approval_request_id"]))
	}
	primary := detailTestFirst(detailTestStr(live["primary_action"]), detailTestStr(run["primary_action"]))
	if !slices.Contains([]string{"interrupt", "queue", "approval", "send"}, primary) {
		primary = "send"
	}
	run["primary_action"] = primary
	conversationID := detailTestFirst(detailTestStr(live["conversation_id"]), detailTestStr(base["conversation_id"]))
	title := detailTestFirst(detailTestStr(live["title"]), detailTestStr(base["title"]))
	if title == conversationID || strings.HasPrefix(strings.ToLower(title), "remote:") || strings.HasPrefix(strings.ToLower(title), "conv_") {
		title = ""
	}
	updatedAt := live["updated_at"]
	if detailTestInt(updatedAt) == 0 {
		updatedAt = base["updated_at"]
	}
	out := map[string]any{
		"conversation_id": conversationID,
		"plugin_id":       detailTestFirst(detailTestStr(live["plugin_id"]), detailTestStr(base["plugin_id"])),
		"title":           title,
		"cwd":             detailTestFirst(detailTestStr(live["cwd"]), detailTestStr(base["cwd"])),
		"actions":         detailTestHubOptions(pick("actions")),
		"plan_mode":       detailTestHubPlanMode(pick("plan_mode")),
		"approval":        approval,
		"primary_action":  primary,
		"run":             run,
		"updated_at":      updatedAt,
	}
	for _, kind := range []string{"model", "reasoning", "permission"} {
		out["current_"+kind] = detailTestHubValue(pick("current_" + kind))
		out[kind+"_options"] = detailTestHubOptions(pick(kind + "_options"))
	}
	return out
}

// detailTestHubValue 对应 Hub 的 canonicalControlValue：只保留 id、label 与 target.option_id。
func detailTestHubValue(v any) map[string]any {
	item := detailTestMap(v)
	id := detailTestFirst(detailTestStr(item["id"]), detailTestStr(item["key"]), detailTestStr(item["value"]),
		detailTestStr(item["displayName"]), detailTestStr(item["display_name"]), detailTestStr(item["label"]))
	if id == "" {
		return nil
	}
	out := map[string]any{"id": id, "label": detailTestFirst(detailTestStr(item["label"]), detailTestStr(item["displayName"]),
		detailTestStr(item["display_name"]), id)}
	if optionID := detailTestStr(detailTestMap(item["target"])["option_id"]); optionID != "" {
		out["target"] = map[string]any{"option_id": optionID}
	}
	return out
}

// detailTestHubOptions 对应 Hub 的 canonicalControlOptions：丢弃空 id 与重复 id，另保留 available、style 与 requires_input。
func detailTestHubOptions(v any) []any {
	out := []any{}
	seen := map[string]bool{}
	for _, item := range detailTestList(v) {
		c := detailTestHubValue(item)
		if c == nil || seen[c["id"].(string)] {
			continue
		}
		seen[c["id"].(string)] = true
		c["available"] = !detailTestHasFalse(item, "available")
		if style := detailTestStr(item["style"]); style != "" {
			c["style"] = style
		}
		if _, ok := item["requires_input"]; ok {
			c["requires_input"] = detailTestBool(item["requires_input"])
		}
		out = append(out, c)
	}
	return out
}

// detailTestHubPlanMode 对应 Hub 的 fallbackCanonicalPlanMode 与 canonicalPlanModeActions：只保留第一个 target.enabled 为
// 布尔值、有标签的 plan.set。
func detailTestHubPlanMode(v any) any {
	source := detailTestMap(v)
	if len(source) == 0 {
		return nil
	}
	actions := []any{}
	for _, item := range detailTestList(source["actions"]) {
		if len(actions) > 0 || detailTestStr(item["id"]) != "plan.set" {
			continue
		}
		enabled, ok := detailTestMap(item["target"])["enabled"].(bool)
		label := detailTestStr(item["label"])
		if !ok || label == "" {
			continue
		}
		actions = append(actions, map[string]any{"id": "plan.set", "label": label, "available": !detailTestHasFalse(item, "available"),
			"requires_input": detailTestBool(item["requires_input"]), "target": map[string]any{"enabled": enabled}})
	}
	return map[string]any{"enabled": detailTestBool(source["enabled"]), "available": detailTestBool(source["available"]), "actions": actions}
}

// detailTestHubApproval 对应 Hub 的 canonicalApprovalSnapshot：没有 approval_request_id 时为 nil；动作的 style 默认为
// secondary。created_at 保留原值（Hub 转为整数毫秒，数值相同）。
func detailTestHubApproval(v any) map[string]any {
	a := detailTestMap(v)
	requestID := detailTestFirst(detailTestStr(a["approval_request_id"]), detailTestStr(a["id"]))
	if requestID == "" {
		return nil
	}
	actions := detailTestHubOptions(a["actions"])
	for _, item := range actions {
		m := item.(map[string]any)
		m["style"] = detailTestFirst(detailTestStr(m["style"]), "secondary")
		m["requires_input"] = detailTestBool(m["requires_input"])
	}
	return map[string]any{
		"active": true, "approval_request_id": requestID, "task_id": detailTestStr(a["task_id"]),
		"title": detailTestStr(a["title"]), "summary": detailTestStr(a["summary"]), "description": detailTestStr(a["description"]),
		"created_at": detailTestNumber(a["created_at"]), "actions": actions,
	}
}

// detailTestHubRun 对应 Hub 的 canonicalRunSnapshot（不含 phase、context 与 trace）：status 只取 idle、running、
// waiting_approval、completed、failed 与 interrupted，其余为 idle；不认识的键（例如 active）被丢弃。
func detailTestHubRun(source map[string]any) map[string]any {
	status := strings.ToLower(detailTestStr(source["status"]))
	switch status {
	case "running", "waiting":
		status = "running"
	case "waiting_approval", "failed", "interrupted", "completed", "idle":
	default:
		status = "idle"
	}
	return map[string]any{
		"task_id": detailTestStr(source["task_id"]), "status": status, "summary": detailTestStr(source["summary"]),
		"preview": detailTestStr(source["preview"]), "interruptible": detailTestBool(source["interruptible"]),
		"can_queue": detailTestBool(source["can_queue"]), "started_at": detailTestNumber(source["started_at"]),
		"updated_at": detailTestNumber(source["updated_at"]), "completed_at": detailTestNumber(source["completed_at"]),
		"error": detailTestStr(source["error"]), "approval_blocked": detailTestBool(source["approval_blocked"]),
		"approval_request_id": detailTestStr(source["approval_request_id"]),
	}
}

func detailTestMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func detailTestList(v any) []map[string]any {
	var out []map[string]any
	if list, ok := v.([]any); ok {
		for _, item := range list {
			if m := detailTestMap(item); len(m) > 0 {
				out = append(out, m)
			}
		}
	}
	return out
}

// detailTestStr 对应 Hub 的 stringFromAny：字符串去掉首尾空白，其他值为空串。
func detailTestStr(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func detailTestFirst(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func detailTestBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func detailTestHasFalse(item map[string]any, key string) bool {
	v, exists := item[key]
	return exists && !detailTestBool(v)
}

func detailTestNumber(v any) any {
	if v == nil {
		return float64(0)
	}
	return v
}

// detailTestInt 对应 Hub 的 int64Value（只处理本插件会给出的数值类型）：解码后的 float64 与未经编码的整数，其他值为 0。
func detailTestInt(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
