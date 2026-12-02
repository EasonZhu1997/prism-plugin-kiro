package adapter

// Feature: prism-plugin-kiro, Property 40: 详情控件按 Option_Catalog 提供或省略
//
// 覆盖：需求 18.2、18.3、18.15、18.16
//
// 随机生成会话最近一次公布的完整 configOptions（model、effortLevel、autopilot 各自可有可无，当前值可已报告、未报告或不在
// 选项中；另有 mode 与无关的配置项，顺序随机），由 Fake 在 Turn 中以 config_option_update 推送。检查 Detail_Snapshot：
//   - 有 configId 为 model 的配置项时含非空的 model_options 与 model.switch，没有时 model_options 为空列表、current_model
//     为 null、actions 不含 model.switch；effortLevel 与 reasoning.switch、autopilot（Autopilot_Setting）与
//     permission.switch 同理；current_permission 等于 autopilot 的 currentValue，on 与 off 的标签为固定中文标签；
//   - 已报告的当前值给出 {id, label, target}，未报告的当前值为 null（目录已知时显式清空，D14）；
//   - 从未得到该会话的配置项时（会话没有加载过）这些键都省略；
//   - 经 Hub 0.1.24 的合并规则（detailTestHubCanonical）与此前缓存的完整详情合并后，缺少的类别不会留下旧的当前值或选项。

import (
	"encoding/json"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// propEDetailKeys 是取自 Option_Catalog 的详情键；propEKinds 是三类可切换的配置项。
var propEDetailKeys = []string{"current_model", "model_options", "current_reasoning", "reasoning_options", "current_permission", "permission_options", "plan_mode"}

var propEKinds = []struct {
	configID, prefix, optionsKey, action string
}{
	{kiro.ConfigIDModel, "model", "model_options", actionModelSwitch},
	{kiro.ConfigIDEffortLevel, "reasoning", "reasoning_options", actionReasoningSwitch},
	{kiro.ConfigIDAutopilot, "permission", "permission_options", actionPermissionSwitch},
}

// propEGenConfigOptions 生成随机的完整 configOptions 列表。
func propEGenConfigOptions(r *rand.Rand) []kiro.ConfigOption {
	var list []kiro.ConfigOption
	gen := func(id string, pool []string) *kiro.ConfigOption {
		if r.Intn(3) == 0 { // 没有该配置项
			return nil
		}
		var values []string
		for _, i := range r.Perm(len(pool))[:1+r.Intn(len(pool))] {
			values = append(values, pool[i]+"=名称 "+pool[i])
		}
		current := ""
		switch k := r.Intn(10); {
		case k < 6: // 已报告，在选项中
			current, _, _ = strings.Cut(propEPick(r, values), "=")
		case k < 8: // 已报告，不在选项中
			current = "zz-outside"
		}
		return detailTestOption(id, current, values...)
	}
	for _, o := range []*kiro.ConfigOption{
		gen(kiro.ConfigIDModel, propEModelPool),
		gen(kiro.ConfigIDEffortLevel, propEEfforts),
	} {
		if o != nil {
			list = append(list, *o)
		}
	}
	if r.Intn(3) != 0 { // Autopilot_Setting：Kiro 总是公布 on 与 off
		current := propEPick(r, []string{"on", "off", ""})
		list = append(list, *detailTestOption(kiro.ConfigIDAutopilot, current, "on=Autopilot", "off=Supervised"))
	}
	if r.Intn(2) == 0 {
		mode := detailTestOption(kiro.ConfigIDMode, "vibe", "vibe", "spec")
		mode.Category = kiro.ConfigCategoryMode
		list = append(list, *mode)
	}
	list = append(list, *detailTestOption("memoryReflection", "on", "on", "off"), *detailTestOption("contentCollection", "enabled", "enabled", "disabled"))
	r.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	return list
}

// propEExpectControls 断言快照 snap（Detail_Snapshot 或 Hub 合并后的详情）中三类控件符合 configOptions：actions 为
// nil 时不检查动作（Hub 合并后的详情另检查）。
func propEExpectControls(t *testing.T, what string, snap map[string]any, opts []kiro.ConfigOption, actions []string) {
	t.Helper()
	for _, k := range propEKinds {
		var opt *kiro.ConfigOption
		for i := range opts {
			if opts[i].ID == k.configID {
				opt = &opts[i]
				break
			}
		}
		var wantIDs []string
		wantCurrent := ""
		if opt != nil {
			for _, v := range opt.Options {
				wantIDs = append(wantIDs, v.Value)
			}
			wantCurrent = opt.CurrentValue
		}
		if got := propEIDs(snap[k.optionsKey]); !slices.Equal(got, wantIDs) {
			t.Errorf("%s：%s 应为 %v，实际为 %v（configOptions %+v）", what, k.optionsKey, wantIDs, got, opts)
		}
		cur := detailTestMap(snap["current_"+k.prefix])
		if got, _ := cur["id"].(string); got != wantCurrent {
			t.Errorf("%s：current_%s 的 id 应为 %q，实际为 %#v", what, k.prefix, wantCurrent, snap["current_"+k.prefix])
		}
		if wantCurrent == "" && len(cur) != 0 {
			t.Errorf("%s：未报告当前值时 current_%s 应为 null，实际为 %#v", what, k.prefix, snap["current_"+k.prefix])
		}
		if actions != nil && slices.Contains(actions, k.action) != (len(wantIDs) > 0) {
			t.Errorf("%s：%s 应%s出现在 actions 中，实际 actions 为 %v", what, k.action, map[bool]string{true: "", false: "不"}[len(wantIDs) > 0], actions)
		}
		if k.configID == kiro.ConfigIDAutopilot {
			for _, c := range detailTestList(snap[k.optionsKey]) {
				want := map[string]string{"on": permissionLabelOn, "off": permissionLabelOff}[detailTestStr(c["id"])]
				if want != "" && c["label"] != want {
					t.Errorf("%s：权限选项 %v 的标签应为 %q", what, c["id"], want)
				}
			}
			if wantCurrent == "on" && cur["label"] != permissionLabelOn || wantCurrent == "off" && cur["label"] != permissionLabelOff {
				t.Errorf("%s：current_permission 的标签不正确：%#v", what, cur)
			}
		}
	}
}

// propEIDs 返回选项列表（插件给出的 []map[string]any，或 JSON 解码后的 []any）中每项的 id。
func propEIDs(v any) []string {
	var out []string
	switch list := v.(type) {
	case []map[string]any:
		for _, item := range list {
			out = append(out, detailTestStr(item["id"]))
		}
	case []any:
		for _, item := range detailTestList(list) {
			out = append(out, detailTestStr(item["id"]))
		}
	}
	return out
}

func TestPropDetailControlsFollowConfigOptions(t *testing.T) {
	propECheck(t, 4001, func(t *testing.T, r *rand.Rand) {
		const id = controlTestSession
		opts := propEGenConfigOptions(r)
		update, err := json.Marshal(map[string]any{"sessionUpdate": kiro.UpdateConfigOption, "configOptions": opts})
		if err != nil {
			t.Fatal(err)
		}
		// 初始目录：Fake 的完整目录（模型支持推理强度，权限为 on），Turn 中被生成的 configOptions 整体替换。
		sc := harnessSessionScenario(id)
		sc.Catalog.Models = []fakeacp.ModelSpec{{Value: "claude-sonnet-4.5", Name: "Claude Sonnet 4.5", EffortLevels: propEEfforts, DefaultEffortLevel: "medium"}}
		sc.Sessions[0].Model, sc.Sessions[0].EffortLevel = "claude-sonnet-4.5", "medium"
		sc.Prompt.Default = &fakeacp.TurnSpec{NoLeadingConfigUpdate: true, Steps: []fakeacp.Step{{Type: fakeacp.StepRaw, Update: update}}}
		h := harnessNew(t, sc)

		// 从未得到该会话的 configOptions：这些键都省略。
		first := controlTestDetail(t, h, id)
		detailTestNoKeys(t, first, propEDetailKeys...)

		// 此前缓存的完整详情（Hub 的缓存）：三类控件都有。
		controlTestLoadCatalog(t, h, id)
		before := controlTestDetail(t, h, id)
		for _, k := range propEKinds {
			if len(propEIDs(before[k.optionsKey])) == 0 {
				t.Fatalf("测试前提：初始详情应有 %s，实际为 %#v", k.optionsKey, before)
			}
		}
		cached := detailTestJSONRoundTrip(t, detailTestHubCanonical(detailTestHubBase(), detailTestJSONRoundTrip(t, before).(map[string]any))).(map[string]any)

		// Kiro 公布新的 configOptions。
		h.waitTurn(h.prompt(id, "触发 config_option_update"))
		h.waitReleased(id)
		snap := controlTestDetail(t, h, id)
		for _, key := range propEDetailKeys[:6] {
			if _, ok := snap[key]; !ok {
				t.Errorf("得到过目录之后 %s 应显式给出（缺少的类别清空），实际缺失", key)
			}
		}
		propEExpectControls(t, "Detail_Snapshot", snap, opts, detailTestActionIDs(snap))
		detailTestCheckHub(t, snap)

		// 按 Hub 的合并规则与旧缓存合并：缺少的类别不留下旧值。
		live := detailTestJSONRoundTrip(t, snap).(map[string]any)
		merged := detailTestJSONRoundTrip(t, detailTestHubCanonical(cached, live)).(map[string]any)
		propEExpectControls(t, "Hub 合并后的详情", merged, opts, nil)
	})
}
