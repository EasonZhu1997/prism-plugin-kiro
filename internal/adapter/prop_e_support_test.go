package adapter

// 本文件是 E 组属性测试（任务 26.3–26.8：会话详情与控制）共用的辅助：以固定种子驱动 testing/quick 的检查循环，每个
// 样本在独立的子测试中运行（各自的 Fake 装置随子测试清理），以及随机的 Option_Catalog 生成器。辅助以 propE 开头，避免与
// 其他组的属性测试重名。生成器只依赖种子，结果可复现。

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"testing/quick"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// propEMaxCount 是每个属性的样本数（不少于 100）。
const propEMaxCount = 100

// propECheck 以固定种子 seed 用 testing/quick 生成 propEMaxCount 个子种子，每个子种子在子测试 seed=<子种子> 中调用 body。
// body 用 t.Errorf 或 t.Fatalf 报告失败；quick 报告的反例就是出错的子种子，可用 -run 'TestXxx/seed=<子种子>' 重现。
func propECheck(t *testing.T, seed int64, body func(t *testing.T, r *rand.Rand)) {
	t.Helper()
	cfg := &quick.Config{MaxCount: propEMaxCount, Rand: rand.New(rand.NewSource(seed))}
	err := quick.Check(func(sub int64) bool {
		return t.Run(fmt.Sprintf("seed=%d", sub), func(t *testing.T) { body(t, rand.New(rand.NewSource(sub))) })
	}, cfg)
	if err != nil {
		t.Error(err)
	}
}

// propEPick 返回 list 中随机的一项。
func propEPick[T any](r *rand.Rand, list []T) T { return list[r.Intn(len(list))] }

// propEModelPool 与 propEModePool 是生成目录时的取值池；模式池含 Kiro 内置的模式与 agent 资源提供的模式。
var (
	propEModelPool = []string{"auto", "claude-sonnet-4.5", "claude-haiku-4.5", "glm-5", "gpt-5", "qwen3-coder"}
	propEModePool  = []string{"vibe", "spec", "quick-spec", "plan", "bug-fix", "autonomous", "semantic_reviewer", "my-agent"}
	propEEfforts   = []string{"low", "medium", "high"}
)

// propECatalog 是随机生成的会话目录：模型目录（部分模型支持推理强度）、当前模型、推理强度、权限与模式目录、当前模式。
type propECatalog struct {
	models    []fakeacp.ModelSpec
	model     string
	effort    string // 当前模型不支持推理强度时为空
	autopilot string
	modes     []string
	mode      string
}

// propEGenCatalog 生成随机目录：1–4 个模型（各以 1/2 概率支持 1–3 档推理强度）、1 到全部的模式（顺序随机，必含至少一个）。
func propEGenCatalog(r *rand.Rand) propECatalog {
	var c propECatalog
	n := 1 + r.Intn(4)
	for _, i := range r.Perm(len(propEModelPool))[:n] {
		m := fakeacp.ModelSpec{Value: propEModelPool[i], Name: "模型 " + propEModelPool[i]}
		if r.Intn(2) == 0 {
			m.EffortLevels = slices.Clone(propEEfforts[:1+r.Intn(len(propEEfforts))])
			m.DefaultEffortLevel = propEPick(r, m.EffortLevels)
		}
		c.models = append(c.models, m)
	}
	cur := propEPick(r, c.models)
	c.model = cur.Value
	if len(cur.EffortLevels) > 0 {
		c.effort = propEPick(r, cur.EffortLevels)
	}
	c.autopilot = propEPick(r, []string{"on", "off"})
	for _, m := range propEModePool {
		if r.Intn(5) < 3 {
			c.modes = append(c.modes, m)
		}
	}
	if len(c.modes) == 0 {
		c.modes = []string{propEPick(r, propEModePool)}
	}
	r.Shuffle(len(c.modes), func(i, j int) { c.modes[i], c.modes[j] = c.modes[j], c.modes[i] })
	c.mode = propEPick(r, c.modes)
	return c
}

// supportsEffort 报告当前模型是否支持推理强度（此时 Kiro 的 configOptions 才有 effortLevel）。
func (c propECatalog) supportsEffort() bool { return c.effort != "" }

// hasMode 报告模式目录是否含 id。
func (c propECatalog) hasMode(id string) bool { return slices.Contains(c.modes, id) }

// scenario 返回预置会话 id 的场景：目录与会话的当前选择取自 c，其余为 Fake 的默认行为。
func (c propECatalog) scenario(id string) *fakeacp.Scenario {
	sc := harnessSessionScenario(id)
	modes := make([]fakeacp.ModeSpec, 0, len(c.modes))
	for _, m := range c.modes {
		modes = append(modes, fakeacp.ModeSpec{ID: m, Name: m})
	}
	sc.Catalog = fakeacp.CatalogSpec{Modes: modes, DefaultMode: c.mode, Models: c.models, DefaultModel: c.model}
	s := &sc.Sessions[0]
	s.Model, s.EffortLevel, s.Autopilot, s.Mode = c.model, c.effort, c.autopilot, c.mode
	return sc
}
