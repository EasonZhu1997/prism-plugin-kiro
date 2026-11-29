package fakeacp

import (
	"sort"
	"strings"
)

// obj 是线上 JSON 对象的简写。encoding/json 按键名排序输出 map，便于比对。
type obj = map[string]any

// 默认值，取自 Kiro CLI 3.7.0 的实测（docs/CONTRACT.md 与 testdata 夹具）。
const (
	defaultVersion   = "3.7.0"
	defaultHolder    = "Kiro IDE"
	defaultHolderPID = 4242
	steerMethod      = "_session/steer"
)

// defaultModes 是实测的模式目录（来自内置 agent 资源）。
var defaultModes = []ModeSpec{
	{ID: "vibe", Name: "Default", Description: "General coding assistance"},
	{ID: "spec", Name: "Spec", Description: "Structured feature development"},
	{ID: "quick-spec", Name: "Quick Spec", Description: "Fast spec workflow: clarify, then auto-generate requirements, design, and tasks"},
	{ID: "bug-fix", Name: "Bug Fix", Description: "Structured bug-fix workflow: investigate, diagnose, and resolve bugs"},
	{ID: "plan", Name: "Plan", Description: "Plan-only mode that helps break ideas down into an implementation plan without making any changes",
		WelcomeMessage: "Transform any idea into fully working code. What do you want to build today?"},
	{ID: "autonomous", Name: "Autonomous", Description: "Autonomous agent execution"},
	{ID: "semantic_reviewer", Name: "semantic_reviewer", Description: "Behavioral, narrative code review of a local or PR diff. Writes a review document and a verdict."},
}

// defaultModels 是 3.7.0 实测的模型目录（docs/CONTRACT.md），hasEffort 都为 false。
var defaultModels = []ModelSpec{
	{Value: "auto", Name: "auto", Description: "Models chosen by task for optimal usage and consistent quality"},
	{Value: "claude-sonnet-4.5", Name: "claude-sonnet-4.5", Description: "Claude Sonnet 4.5 model"},
	{Value: "claude-haiku-4.5", Name: "claude-haiku-4.5", Description: "Claude Haiku 4.5 model"},
	{Value: "deepseek-3.2", Name: "deepseek-3.2", Description: "DeepSeek 3.2 model"},
	{Value: "minimax-m2.5", Name: "minimax-m2.5", Description: "MiniMax M2.5 model"},
	{Value: "minimax-m2.1", Name: "minimax-m2.1", Description: "MiniMax M2.1 model"},
	{Value: "glm-5", Name: "glm-5", Description: "GLM 5 model"},
	{Value: "qwen3-coder-next", Name: "qwen3-coder-next", Description: "Qwen3 Coder Next model"},
}

// defaultEffortLevels 是 CatalogSpec.EffortLevel 打开时默认模型目录使用的推理强度。
var defaultEffortLevels = []string{"low", "medium", "high"}

// effortLevelNames 是推理强度配置项选项的显示名（夹具中 xHigh 的大小写与实测一致）。
var effortLevelNames = map[string]string{"none": "None", "low": "Low", "medium": "Medium", "high": "High", "xhigh": "xHigh", "max": "Max"}

// defaultExtensionMethods 是实测的 Extension_Method_List（55 个，不含 _session/steer）。
var defaultExtensionMethods = []string{
	"_kiro/knowledge",
	"_kiro/memory/list",
	"_kiro/memory/get",
	"_kiro/memory/create",
	"_kiro/memory/update",
	"_kiro/memory/delete",
	"_kiro/memory/import",
	"_kiro/memory/export",
	"_kiro/memory/getImportPrompt",
	"_kiro/memory/getSyncStatus",
	"_kiro/memory/sync",
	"_kiro/codeIntelligence",
	"_kiro/environment/start_ssh_session",
	"_kiro/environment/get_network_configuration",
	"_kiro/session/context",
	"_kiro/session/compact",
	"_kiro/session/recap",
	"_kiro/session/export",
	"_kiro/session/history",
	"_kiro/session/recordRelationship",
	"_kiro/session/delete",
	"_kiro/session/rename",
	"_kiro/job/cancel",
	"_kiro/job/output",
	"_kiro/job/moveToBackground",
	"_kiro/config/template",
	"_kiro/permissions/presets/list",
	"_kiro/permissions/presets/stores",
	"_kiro/permissions/presets/add",
	"_kiro/permissions/presets/remove",
	"_kiro/configuration/getState",
	"_kiro/configuration/set",
	"_kiro/gateway/setKey",
	"_kiro/gateway/removeKey",
	"_kiro/workflow/new",
	"_kiro/workflow/invoke",
	"_kiro/workflow/load",
	"_kiro/workflow/inspect",
	"_kiro/workflow/list",
	"_kiro/workflow/pause",
	"_kiro/workflow/cancel",
	"_kiro/workflow/delete",
	"_kiro/workflow/listRecipes",
	"_kiro/workflow/listWatchHandlers",
	"_kiro/workflow/resumeAll",
	"_kiro/workflow/retry",
	"_kiro/workflow/update",
	"_kiro/workflow/resume",
	"_kiro/sourceProviders/list",
	"_kiro/sourceProviders/listResources",
	"_kiro/environment/create_sandbox",
	"_kiro/environment/resume_sandbox",
	"_kiro/environment/stop_sandbox",
	"_kiro/environment/delete_sandbox",
	"_kiro/environment/update_sandbox",
}

// DefaultExtensionMethods 返回实测的 Extension_Method_List 副本。
func DefaultExtensionMethods() []string { return append([]string(nil), defaultExtensionMethods...) }

// defaultPermissionOptions 是实测的四个 Permission_Option。
var defaultPermissionOptions = []PermissionOption{
	{OptionID: "accept", Name: "Allow", Kind: "allow_once"},
	{OptionID: "always-accept", Name: "Always allow", Kind: "allow_always"},
	{OptionID: "reject", Name: "Deny", Kind: "reject_once"},
	{OptionID: "always-reject", Name: "Always deny", Kind: "reject_always"},
}

// elevatedWarning 是以管理员身份运行时 kiro-cli 写到 stderr 的两行提权警告（逐字取自实测）。
var elevatedWarning = []string{
	"Warning: Kiro CLI is running as Administrator. Tools and commands have elevated access to files and system settings. Restart in a terminal without administrator privileges unless elevated access is intentional.",
	"Hide this warning: kiro-cli settings app.warnOnElevatedPrivileges false",
}

// catalog 返回补齐默认值后的目录。
func (sc *Scenario) catalog() CatalogSpec {
	cat := sc.Catalog
	if cat.Modes == nil {
		cat.Modes = defaultModes
	}
	if cat.Models == nil {
		cat.Models = defaultModels
		if cat.EffortLevel {
			models := make([]ModelSpec, len(defaultModels))
			copy(models, defaultModels)
			for i := range models {
				if models[i].Value != "auto" {
					models[i].EffortLevels = defaultEffortLevels
					models[i].DefaultEffortLevel = "medium"
				}
			}
			cat.Models = models
		}
	}
	if cat.DefaultMode == "" && len(cat.Modes) > 0 {
		cat.DefaultMode = cat.Modes[0].ID
	}
	if cat.DefaultModel == "" && len(cat.Models) > 0 {
		cat.DefaultModel = cat.Models[0].Value
	}
	if cat.DefaultAutopilot == "" {
		cat.DefaultAutopilot = "on"
	}
	return cat
}

func (cat CatalogSpec) model(value string) (ModelSpec, bool) {
	for _, m := range cat.Models {
		if m.Value == value {
			return m, true
		}
	}
	return ModelSpec{}, false
}

func (cat CatalogSpec) hasMode(id string) bool {
	for _, m := range cat.Modes {
		if m.ID == id {
			return true
		}
	}
	return false
}

// defaultEffort 返回模型的默认推理强度；模型不支持推理强度时返回空串。
func (cat CatalogSpec) defaultEffort(model string) string {
	m, ok := cat.model(model)
	if !ok || len(m.EffortLevels) == 0 {
		return ""
	}
	if m.DefaultEffortLevel != "" {
		return m.DefaultEffortLevel
	}
	return m.EffortLevels[0]
}

func modeMeta(m ModeSpec) obj {
	kiro := obj{"resource": obj{"resourceType": "agent", "source": obj{"origin": "bundled"}}, "source": "bundled"}
	if m.WelcomeMessage != "" {
		kiro["welcomeMessage"] = m.WelcomeMessage
	}
	return obj{"kiro": kiro}
}

// modesValue 构造 session/new 与 session/load 响应中的 modes。
func (cat CatalogSpec) modesValue(current string) obj {
	modes := make([]any, 0, len(cat.Modes))
	for _, m := range cat.Modes {
		entry := obj{"_meta": modeMeta(m), "id": m.ID, "name": nonEmpty(m.Name, m.ID)}
		if m.Description != "" {
			entry["description"] = m.Description
		}
		modes = append(modes, entry)
	}
	return obj{"currentModeId": current, "availableModes": modes}
}

// configOptions 构造会话完整的 configOptions 列表，顺序与实测一致：
// mode、model、effortLevel（当前模型支持时）、memoryReflection、autopilot、sessionToolsMessaging、contentCollection。
func (cat CatalogSpec) configOptions(s *session) []any {
	var list []any
	if !cat.NoModeConfigOption {
		opts := make([]any, 0, len(cat.Modes))
		for _, m := range cat.Modes {
			o := obj{"_meta": modeMeta(m), "name": nonEmpty(m.Name, m.ID), "value": m.ID}
			if m.Description != "" {
				o["description"] = m.Description
			}
			opts = append(opts, o)
		}
		list = append(list, obj{"category": "mode", "currentValue": s.mode, "id": "mode", "name": "Mode", "options": opts, "type": "select"})
	}
	models := make([]any, 0, len(cat.Models))
	for _, m := range cat.Models {
		kiro := obj{"hasEffort": len(m.EffortLevels) > 0, "rateMultiplier": 1, "rateUnit": "Credit", "thinkingToggleable": m.ThinkingToggleable}
		if m.ThinkingToggleable {
			kiro["defaultThinkingEnabled"] = m.DefaultThinkingEnabled
		}
		if len(m.EffortLevels) > 0 {
			kiro["effortLevels"] = append([]string(nil), m.EffortLevels...)
			kiro["defaultEffortLevel"] = cat.defaultEffort(m.Value)
			kiro["effortSchemaPath"] = "output_config"
		}
		o := obj{"_meta": obj{"kiro": kiro}, "name": nonEmpty(m.Name, m.Value), "value": m.Value}
		if m.Description != "" {
			o["description"] = m.Description
		}
		models = append(models, o)
	}
	list = append(list, obj{"category": "model", "currentValue": s.model, "id": "model", "name": "Model", "options": models, "type": "select"})
	if m, ok := cat.model(s.model); ok && len(m.EffortLevels) > 0 {
		opts := make([]any, 0, len(m.EffortLevels))
		for _, lv := range m.EffortLevels {
			opts = append(opts, obj{"name": nonEmpty(effortLevelNames[lv], lv), "value": lv})
		}
		list = append(list, obj{"category": "thought_level", "currentValue": s.effort, "id": "effortLevel", "name": "Effort", "options": opts, "type": "select"})
	}
	list = append(list, obj{"currentValue": s.memoryReflection, "description": "Allow this session to reflect on new memory", "id": "memoryReflection",
		"name": "Memory reflection", "options": []any{obj{"name": "On", "value": "on"}, obj{"name": "Off", "value": "off"}}, "type": "select"})
	if !cat.NoAutopilot {
		list = append(list, obj{"currentValue": s.autopilot, "id": "autopilot", "name": "Autopilot", "options": []any{
			obj{"description": "Agent executes tools without confirmation", "name": "Autopilot", "value": "on"},
			obj{"description": "Agent asks for approval before file changes", "name": "Supervised", "value": "off"},
		}, "type": "select"})
	}
	list = append(list, obj{"currentValue": s.sessionToolsMessaging, "description": "Let other sessions message this session, and let it message them",
		"id": "sessionToolsMessaging", "name": "Session messaging", "options": []any{obj{"name": "On", "value": "on"}, obj{"name": "Off", "value": "off"}}, "type": "select"})
	list = append(list, obj{"currentValue": s.contentCollection, "id": "contentCollection", "name": "Content Collection", "options": []any{
		obj{"description": "Allow content to be used for service improvement", "name": "Enabled", "value": "enabled"},
		obj{"description": "Opt out of content collection", "name": "Disabled", "value": "disabled"},
	}, "type": "select"})
	return list
}

// configValues 返回会话某个配置项可接受的取值；配置项不存在时 ok 为 false。
func (cat CatalogSpec) configValues(s *session, configID string) (values []string, ok bool) {
	switch configID {
	case "mode":
		if cat.NoModeConfigOption {
			return nil, false
		}
		for _, m := range cat.Modes {
			values = append(values, m.ID)
		}
		return values, true
	case "model":
		for _, m := range cat.Models {
			values = append(values, m.Value)
		}
		return values, true
	case "effortLevel":
		m, found := cat.model(s.model)
		if !found || len(m.EffortLevels) == 0 {
			return nil, false
		}
		return m.EffortLevels, true
	case "autopilot":
		if cat.NoAutopilot {
			return nil, false
		}
		return []string{"on", "off"}, true
	case "memoryReflection", "sessionToolsMessaging":
		return []string{"on", "off"}, true
	case "contentCollection":
		return []string{"enabled", "disabled"}, true
	}
	return nil, false
}

// extensionMethods 返回本场景公布的 Extension_Method_List。
func (sc *Scenario) extensionMethods() []string {
	spec := sc.Initialize
	var list []string
	if spec.ExtensionMethods != nil {
		list = append(list, spec.ExtensionMethods...)
	} else {
		list = append(list, defaultExtensionMethods...)
	}
	add := append([]string(nil), spec.AddExtensionMethods...)
	if spec.Steer {
		add = append(add, steerMethod)
	}
	for _, m := range add {
		if !contains(list, m) {
			list = append(list, m)
		}
	}
	if len(spec.RemoveExtensionMethods) > 0 {
		kept := list[:0:0]
		for _, m := range list {
			if !contains(spec.RemoveExtensionMethods, m) {
				kept = append(kept, m)
			}
		}
		list = kept
	}
	if list == nil {
		list = []string{}
	}
	return list
}

// initializeResult 构造 Initialize_Result：只有 protocolVersion、agentCapabilities 与 authMethods，没有 agentInfo。
func (sc *Scenario) initializeResult(pid int) obj {
	spec := sc.Initialize
	sessionCaps := obj{}
	if boolOr(spec.Close, true) {
		sessionCaps["close"] = obj{}
	}
	if boolOr(spec.Delete, true) {
		sessionCaps["delete"] = obj{}
	}
	if boolOr(spec.Fork, true) {
		sessionCaps["fork"] = obj{"_meta": obj{"kiro": obj{"messageId": true}}}
	}
	if boolOr(spec.List, true) {
		sessionCaps["list"] = obj{}
	}
	logDir := `~\.kiro\logs\20260101T000000000-` + itoa(pid)
	kiro := obj{
		"autoCompactionThreshold": obj{"default": 80, "max": 80, "min": 0},
		"autoMoveToBackground":    true,
		"checkpoints":             true,
		"codeReview":              false,
		"executionTargets":        []string{"local", "cloud-sandbox"},
		"extensionMethods":        sc.extensionMethods(),
		"logging": obj{
			"channels": []any{
				obj{"filePath": logDir + `\kiro.log`, "name": "kiro"},
				obj{"filePath": logDir + `\mcp.log`, "name": "mcp"},
				obj{"filePath": logDir + `\powers.log`, "name": "powers"},
			},
			"logDir": logDir,
		},
		"modelFallbackReporting": true,
		"policyNotifications":    true,
		"replayMarking":          true,
		"sessionList":            true,
		"sessionListScopes":      []string{"workspace", "user"},
		"sessionSources":         []string{"local", "remote"},
		"sharedModelPicker":      true,
		"sourceProviders":        true,
		"strictSessionLoad":      true,
	}
	return obj{
		"agentCapabilities": obj{
			"_meta":               obj{"kiro": kiro},
			"loadSession":         boolOr(spec.LoadSession, true),
			"mcpCapabilities":     obj{"http": true, "sse": true},
			"promptCapabilities":  obj{"embeddedContext": true, "image": boolOr(spec.Image, true)},
			"sessionCapabilities": sessionCaps,
		},
		"authMethods": []any{
			obj{"id": "aws-builder-id", "name": "AWS Builder ID"},
			obj{"id": "aws-iam-identity-center", "name": "AWS IAM Identity Center"},
		},
		"protocolVersion": 1,
	}
}

// baselineMethods 是不受能力声明约束、总可调用的标准方法。
var baselineMethods = map[string]bool{
	"initialize":                true,
	"authenticate":              true,
	"session/new":               true,
	"session/prompt":            true,
	"session/cancel":            true,
	"session/set_mode":          true,
	"session/set_config_option": true,
}

// advertised 判断方法是否已公布：标准方法看 Initialize_Result 的能力，Kiro 扩展看 Extension_Method_List。
func (sc *Scenario) advertised(method string) bool {
	if baselineMethods[method] {
		return true
	}
	spec := sc.Initialize
	switch method {
	case "session/load":
		return boolOr(spec.LoadSession, true)
	case "session/list":
		return boolOr(spec.List, true)
	case "session/delete":
		return boolOr(spec.Delete, true)
	case "session/close":
		return boolOr(spec.Close, true)
	case "session/fork":
		return boolOr(spec.Fork, true)
	}
	if strings.HasPrefix(method, "_") {
		return contains(sc.extensionMethods(), method)
	}
	return false
}

func nonEmpty(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
