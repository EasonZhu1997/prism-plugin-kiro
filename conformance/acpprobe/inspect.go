package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// 本文件是解析与汇总 JSON 的小工具，只读不改，供场景与脱敏共用。

func decodeAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func boolPtr(b bool) *bool { return &b }

// path 沿对象键逐级取值，任一级不是对象时返回 nil。
func path(v any, keys ...string) any {
	cur := v
	for _, k := range keys {
		m := asMap(cur)
		if m == nil {
			return nil
		}
		cur = m[k]
	}
	return cur
}

func jsonType(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "bool"
	case json.Number, float64:
		return "number"
	case []any:
		if len(t) == 0 {
			return "array(empty)"
		}
		return "array"
	case map[string]any:
		if len(t) == 0 {
			return "object(empty)"
		}
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// walkLeaves 对每个叶子值调用 fn；数组下标写作 []，空对象与空数组也算叶子。
func walkLeaves(v any, prefix string, fn func(p string, leaf any)) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			fn(prefix, t)
			return
		}
		for k, c := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			walkLeaves(c, p, fn)
		}
	case []any:
		if len(t) == 0 {
			fn(prefix, t)
			return
		}
		for _, c := range t {
			walkLeaves(c, prefix+"[]", fn)
		}
	default:
		fn(prefix, t)
	}
}

// keyPathsOf 返回值中所有叶子的“键路径:类型”，已排序。
func keyPathsOf(v any) []string {
	set := map[string]struct{}{}
	walkLeaves(v, "", func(p string, leaf any) { set[p+":"+jsonType(leaf)] = struct{}{} })
	return sortedKeys(set)
}

func lastSeg(p string) string {
	p = strings.TrimSuffix(p, "[]")
	if i := strings.LastIndex(p, "."); i >= 0 {
		return p[i+1:]
	}
	return p
}

// 这些键的字符串值通常是枚举，汇总时记录取值。
var enumKeys = map[string]bool{
	"source": true, "status": true, "agentMode": true, "kind": true, "engine": true,
	"type": true, "state": true, "scope": true, "sessionUpdate": true, "stopReason": true,
}

// 键路径中出现这些词时，可能与会话占用有关。
var occupancyWords = []string{"lease", "lock", "owner", "pid", "inuse", "in_use", "active", "open", "busy", "attach", "holder", "process", "running"}

// enumValue 只保留短小、不像路径的枚举值，其余写作占位，避免把隐私带进汇总。
func enumValue(s string) string {
	if len([]rune(s)) > 40 || strings.ContainsAny(s, `\/@`) {
		return "<长字符串或路径>"
	}
	return s
}

// summarizeList 汇总 session/list 的会话项：字段路径、枚举取值、占用相关字段等，不含 ID、标题与路径。
func summarizeList(all []any) map[string]any {
	keys := map[string]struct{}{}
	enum := map[string]map[string]int{}
	cwds := map[string]struct{}{}
	combos := map[string]int{}
	hints := map[string]struct{}{}
	for _, e := range all {
		m := asMap(e)
		cwds[asString(m["cwd"])] = struct{}{}
		walkLeaves(m, "", func(p string, leaf any) {
			keys[p+":"+jsonType(leaf)] = struct{}{}
			add := func(val string) {
				if enum[p] == nil {
					enum[p] = map[string]int{}
				}
				enum[p][val]++
			}
			switch t := leaf.(type) {
			case string:
				if enumKeys[lastSeg(p)] {
					add(enumValue(t))
				}
			case bool:
				add(strconv.FormatBool(t))
			}
			lower := strings.ToLower(p)
			for _, w := range occupancyWords {
				if strings.Contains(lower, w) {
					hints[p] = struct{}{}
				}
			}
		})
		combo := fmt.Sprintf("source=%s status=%s agentMode=%s executionTarget=%s",
			enumValue(asString(path(m, "_meta", "kiro", "source"))),
			enumValue(asString(path(m, "_meta", "kiro", "status"))),
			enumValue(asString(path(m, "_meta", "kiro", "agentMode"))),
			enumValue(asString(path(m, "_meta", "kiro", "executionTarget", "kind"))))
		combos[combo]++
	}
	return map[string]any{
		"total":              len(all),
		"entryKeyPaths":      sortedKeys(keys),
		"enumValues":         enum,
		"distinctCwdCount":   len(cwds),
		"combos":             combos,
		"occupancyHintPaths": sortedKeys(hints),
	}
}

// summarizeGetState 汇总 _kiro/configuration/getState 的结果：顶层键、视图与设置项的 krn。
func summarizeGetState(v any) map[string]any {
	m := asMap(v)
	out := map[string]any{"resultKeys": sortedKeys(m), "view": m["view"]}
	var krns []string
	valueTypes := map[string]string{}
	settingKeys := map[string]struct{}{}
	for _, st := range asSlice(m["settings"]) {
		sm := asMap(st)
		k := asString(sm["krn"])
		krns = append(krns, k)
		valueTypes[k] = jsonType(sm["value"])
		for sk := range sm {
			settingKeys[sk] = struct{}{}
		}
	}
	sort.Strings(krns)
	out["settingsCount"] = len(asSlice(m["settings"]))
	out["settingKrns"] = krns
	out["settingValueTypes"] = valueTypes
	out["settingKeys"] = sortedKeys(settingKeys)
	if layers, ok := m["layers"]; ok {
		out["layersType"] = jsonType(layers)
		out["layersKeyPaths"] = keyPathsOf(layers)
	}
	return out
}

// summarizeUpdateObjects 汇总一组 sessionUpdate 对象（session/update 的 update，或历史扩展返回的 updates）。
func summarizeUpdateObjects(objs []any) map[string]any {
	types := map[string]int{}
	infoKinds := map[string]int{}
	toolStatuses := map[string]int{}
	failureReasons := map[string]int{}
	contentTypes := map[string]int{}
	keysByType := map[string]map[string]struct{}{}
	replayMarked, replayFalse, replayAbsent := 0, 0, 0
	var order []string
	for _, o := range objs {
		upd := asMap(o)
		t := asString(upd["sessionUpdate"])
		types[t]++
		if len(order) < 200 {
			order = append(order, t)
		}
		if t == "session_info_update" {
			infoKinds[enumValue(asString(path(upd, "_meta", "kiro", "kind")))]++
		}
		switch r := path(upd, "_meta", "kiro", "replay").(type) {
		case bool:
			if r {
				replayMarked++
			} else {
				replayFalse++
			}
		default:
			replayAbsent++
		}
		if t == "tool_call" || t == "tool_call_update" {
			if st := asString(upd["status"]); st != "" {
				toolStatuses[t+":"+st]++
			}
			if fr := asString(path(upd, "_meta", "kiro", "failureReason")); fr != "" {
				failureReasons[enumValue(fr)]++
			}
		}
		if ct := asString(path(upd, "content", "type")); ct != "" {
			contentTypes[t+":"+ct]++
		}
		ks := keysByType[t]
		if ks == nil {
			ks = map[string]struct{}{}
			keysByType[t] = ks
		}
		walkLeaves(upd, "", func(p string, leaf any) { ks[p+":"+jsonType(leaf)] = struct{}{} })
	}
	keyPaths := map[string][]string{}
	for t, ks := range keysByType {
		keyPaths[t] = sortedKeys(ks)
	}
	return map[string]any{
		"total":          len(objs),
		"types":          types,
		"order":          order,
		"infoKinds":      infoKinds,
		"toolStatuses":   toolStatuses,
		"failureReasons": failureReasons,
		"contentTypes":   contentTypes,
		"replayMarked":   replayMarked,
		"replayFalse":    replayFalse,
		"replayAbsent":   replayAbsent,
		"keyPathsByType": keyPaths,
	}
}

// summarizeNotifications 汇总一组入站消息：本会话的 session/update、其他会话的更新、其他通知与入站请求。
func summarizeNotifications(items []json.RawMessage, sessionID string) map[string]any {
	var updates []any
	other := map[string]int{}
	requests := map[string]int{}
	for _, raw := range items {
		m := asMap(decodeAny(raw))
		method := asString(m["method"])
		hasRequestID := m["id"] != nil
		switch {
		case hasRequestID:
			requests[method]++
		case method == "session/update":
			params := asMap(m["params"])
			if sessionID != "" && asString(params["sessionId"]) != sessionID {
				other["session/update（其他会话）"]++
				continue
			}
			updates = append(updates, params["update"])
		default:
			other[method]++
		}
	}
	out := summarizeUpdateObjects(updates)
	out["otherNotifications"] = other
	out["inboundRequests"] = requests
	return out
}

// configOption 是 configOptions 中的一项（只取探针需要的字段）。
type configOption struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Category string   `json:"category,omitempty"`
	Type     string   `json:"type,omitempty"`
	Current  string   `json:"currentValue,omitempty"`
	Values   []string `json:"values"`
	// HasEffort 是选项 _meta.kiro.hasEffort 为 true 的取值（模型配置项中公布了推理强度的模型）。
	HasEffort []string `json:"hasEffort,omitempty"`
}

// sessionInfo 是探针创建的会话及其最近一次公布的模式与配置项。
type sessionInfo struct {
	ID          string
	Label       string
	Cwd         string
	CurrentMode string
	Modes       []string
	Config      map[string]*configOption
}

func (s *sessionInfo) summary() map[string]any {
	return map[string]any{"label": s.Label, "currentMode": s.CurrentMode, "modes": s.Modes, "config": s.Config}
}

func scalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return ""
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// parseSetup 从 session/new 或 session/load 的结果读取 sessionId、modes 与 configOptions。
func parseSetup(res map[string]any, s *sessionInfo) {
	if id := asString(res["sessionId"]); id != "" {
		s.ID = id
	}
	if modes := asMap(res["modes"]); modes != nil {
		s.CurrentMode = asString(modes["currentModeId"])
		s.Modes = nil
		for _, m := range asSlice(modes["availableModes"]) {
			if id := asString(asMap(m)["id"]); id != "" {
				s.Modes = append(s.Modes, id)
			}
		}
	}
	if opts := asSlice(res["configOptions"]); opts != nil {
		s.Config = parseConfigOptions(opts)
	}
	modesFromConfig(s)
}

// modesFromConfig 用类别为 mode 的配置项刷新当前模式（Kiro 在 configOptions 与 modes 中同时公布模式，
// 切换模式后只推送 config_option_update）；没有 modes 字段时也用它补全模式列表。
func modesFromConfig(s *sessionInfo) {
	for _, c := range s.Config {
		if c.Category == "mode" || c.ID == "mode" {
			if c.Current != "" {
				s.CurrentMode = c.Current
			}
			if len(s.Modes) == 0 {
				s.Modes = append([]string(nil), c.Values...)
			}
			return
		}
	}
}

func parseConfigOptions(opts []any) map[string]*configOption {
	out := map[string]*configOption{}
	for _, o := range opts {
		m := asMap(o)
		id := asString(m["id"])
		if id == "" {
			continue
		}
		out[id] = &configOption{
			ID:        id,
			Name:      asString(m["name"]),
			Category:  asString(m["category"]),
			Type:      asString(m["type"]),
			Current:   scalarString(m["currentValue"]),
			Values:    flattenOptionValues(asSlice(m["options"])),
			HasEffort: effortOptionValues(asSlice(m["options"])),
		}
	}
	return out
}

// effortOptionValues 展开选项（含分组选项）中 _meta.kiro.hasEffort 为 true 的 value。
func effortOptionValues(opts []any) []string {
	var out []string
	for _, o := range opts {
		m := asMap(o)
		if v, ok := m["value"]; ok {
			if path(m, "_meta", "kiro", "hasEffort") == true {
				out = append(out, scalarString(v))
			}
			continue
		}
		if sub := asSlice(m["options"]); sub != nil {
			out = append(out, effortOptionValues(sub)...)
		}
	}
	return out
}

// flattenOptionValues 展开选项（含分组选项）的 value。
func flattenOptionValues(opts []any) []string {
	var out []string
	for _, o := range opts {
		m := asMap(o)
		if v, ok := m["value"]; ok {
			out = append(out, scalarString(v))
			continue
		}
		if sub := asSlice(m["options"]); sub != nil {
			out = append(out, flattenOptionValues(sub)...)
		}
	}
	return out
}

// applyUpdates 用窗口内的 current_mode_update 与 config_option_update 刷新会话的当前选择。
func applyUpdates(s *sessionInfo, items []inbound) {
	for _, it := range items {
		if it.msg.Method != "session/update" {
			continue
		}
		params := asMap(decodeAny(it.msg.Params))
		if asString(params["sessionId"]) != s.ID {
			continue
		}
		upd := asMap(params["update"])
		switch asString(upd["sessionUpdate"]) {
		case "current_mode_update":
			if id := asString(upd["currentModeId"]); id != "" {
				s.CurrentMode = id
			}
		case "config_option_update":
			if opts := asSlice(upd["configOptions"]); opts != nil {
				s.Config = parseConfigOptions(opts)
				modesFromConfig(s)
			}
		}
	}
}

func currentOf(s *sessionInfo, configID string) string {
	if c := s.Config[configID]; c != nil {
		return c.Current
	}
	return ""
}

func firstOther(values []string, current string) string {
	for _, v := range values {
		if v != "" && v != current {
			return v
		}
	}
	return ""
}

// pickSpecMode 优先选择设计中 Spec 模式对应的 quick-spec，其次是名称含 spec 的其他模式，
// 否则选第一个不同的模式。
func pickSpecMode(s *sessionInfo) string {
	for _, m := range s.Modes {
		if m == "quick-spec" && m != s.CurrentMode {
			return m
		}
	}
	for _, m := range s.Modes {
		if m != s.CurrentMode && strings.Contains(strings.ToLower(m), "spec") {
			return m
		}
	}
	return firstOther(s.Modes, s.CurrentMode)
}

// altSelections 为会话 B 选出与会话 A 当前值不同的 modeId、modelId 与 effortLevel。modelId 优先选公布了
// 推理强度（hasEffort）的模型，这样会话 B 的 configOptions 才可能带 effortLevel，供会话 E 测试 _meta.kiro.effortLevel。
func altSelections(a *sessionInfo) map[string]any {
	m := map[string]any{}
	if alt := firstOther(a.Modes, a.CurrentMode); alt != "" {
		m["modeId"] = alt
	}
	if c := a.Config["model"]; c != nil {
		alt := firstOther(c.HasEffort, c.Current)
		if alt == "" {
			alt = firstOther(c.Values, c.Current)
		}
		if alt != "" {
			m["modelId"] = alt
		}
	}
	if c := a.Config["effortLevel"]; c != nil {
		if alt := firstOther(c.Values, c.Current); alt != "" {
			m["effortLevel"] = alt
		}
	}
	return m
}

func sessionOf(in inbound) string {
	return asString(asMap(decodeAny(in.msg.Params))["sessionId"])
}

func updateTypeOf(in inbound) string {
	return asString(path(decodeAny(in.msg.Params), "update", "sessionUpdate"))
}

func raws(items []inbound) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		out = append(out, it.raw)
	}
	return out
}

// pickOption 按 kind 的优先顺序选出一个权限选项。
func pickOption(options []any, kinds ...string) map[string]any {
	for _, k := range kinds {
		for _, o := range options {
			if m := asMap(o); asString(m["kind"]) == k {
				return m
			}
		}
	}
	return nil
}

func pickOptionPrefix(options []any, prefix string) map[string]any {
	for _, o := range options {
		if m := asMap(o); strings.HasPrefix(asString(m["kind"]), prefix) {
			return m
		}
	}
	return nil
}

func optionKinds(options []any) []string {
	var out []string
	for _, o := range options {
		out = append(out, asString(asMap(o)["kind"]))
	}
	return out
}

func typesOf(objs []any) []string {
	var out []string
	for _, o := range objs {
		out = append(out, asString(asMap(o)["sessionUpdate"]))
	}
	return out
}
