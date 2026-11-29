package kiro

// 本文件实现按会话缓存的 Option_Catalog（设计 Session, Turn and Option State）：Agent_Mode 目录（modes 与 category
// 为 mode 的配置项）、configId 为 model、effortLevel 与 autopilot 的配置项，以及各自的当前值（当前模式取 mode 配置项
// 的 currentValue）。来源只有 session/new、session/load 的响应与 config_option_update（以及出现时的
// current_mode_update）；_kiro/configuration/getState 不含这些目录，插件不调用。会话关闭后目录与当前值仍保留，
// 供 readDetail 与后续校验使用；最近一次得到的目录供草稿使用（需求 12.1、12.2）。

import (
	"reflect"
	"slices"
)

// OptionCatalog 是一个会话的 Option_Catalog 与当前选择（需求 12.1、13.4、18.2–18.4、18.15）。
type OptionCatalog struct {
	// Modes 是 Agent_Mode 目录：category 为 mode 的配置项的选项在前，modes.availableModes 中其余的模式在后，按 id
	// 去重。模式来自 agent 资源，随内置与用户的 agent 变化，不写死。
	Modes []SessionMode
	// CurrentMode 是当前模式：mode 配置项的 currentValue（模式变化实测只经它通知），没有该配置项时取
	// modes.currentModeId；未知时为空。
	CurrentMode string
	// Model、EffortLevel 与 Autopilot 是 configId 为 model、effortLevel 与 autopilot（Autopilot_Setting）的配置项，
	// 含全部选项与 currentValue；Kiro 没有公布时为 nil（3.7.0 没有 effortLevel）。
	Model       *ConfigOption
	EffortLevel *ConfigOption
	Autopilot   *ConfigOption
}

// HasMode 报告模式目录是否包含 id。
func (c OptionCatalog) HasMode(id string) bool {
	for _, md := range c.Modes {
		if md.ID == id {
			return true
		}
	}
	return false
}

// CatalogChange 是交给 SessionHooks.CatalogChanged 的目录变化：session/load 返回后，会话的 Option_Catalog 或当前
// 选择与加载前不同，包括加载前从未得到过该会话的目录（需求 13.11）。
type CatalogChange struct {
	SessionID string
	Catalog   OptionCatalog
}

// Catalog 返回会话最近一次的 Option_Catalog 与当前选择；会话关闭后仍保留。从未得到过该会话的目录时 ok 为 false。
func (m *SessionManager) Catalog(sessionID string) (OptionCatalog, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[sessionID]
	if s == nil || !s.catalog.ok {
		return OptionCatalog{}, false
	}
	return s.catalog.derive(), true
}

// LatestCatalog 返回最近一次从任意会话得到的 Option_Catalog，供草稿使用（需求 12.1）；尚未从任何会话得到目录时
// ok 为 false，草稿省略全部选项（需求 12.2）。
func (m *SessionManager) LatestCatalog() (OptionCatalog, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.latest.ok {
		return OptionCatalog{}, false
	}
	return m.latest.derive(), true
}

// sessCatalog 是目录的原始来源：最近一次响应或更新中的 modes 与完整的 configOptions。切片在写入时复制、之后
// 只读，因此可以在会话与 SessionManager.latest 之间共享。
type sessCatalog struct {
	ok      bool
	modes   *SessionModes
	options []ConfigOption
}

// derive 由原始来源生成 OptionCatalog；结果与来源不共享可变数据。
func (c sessCatalog) derive() OptionCatalog {
	var out OptionCatalog
	if !c.ok {
		return out
	}
	for i := range c.options {
		o := &c.options[i]
		switch o.ID {
		case ConfigIDModel:
			if out.Model == nil {
				out.Model = sessCloneOption(o)
			}
		case ConfigIDEffortLevel:
			if out.EffortLevel == nil {
				out.EffortLevel = sessCloneOption(o)
			}
		case ConfigIDAutopilot:
			if out.Autopilot == nil {
				out.Autopilot = sessCloneOption(o)
			}
		}
	}
	seen := map[string]bool{}
	if i := sessModeOptionIndex(c.options); i >= 0 {
		mode := c.options[i]
		for _, v := range mode.Options {
			if v.Value == "" || seen[v.Value] {
				continue
			}
			seen[v.Value] = true
			out.Modes = append(out.Modes, SessionMode{ID: v.Value, Name: v.Name, Description: v.Description})
		}
		out.CurrentMode = mode.CurrentValue
	}
	if c.modes != nil {
		for _, md := range c.modes.AvailableModes {
			if md.ID == "" || seen[md.ID] {
				continue
			}
			seen[md.ID] = true
			out.Modes = append(out.Modes, md)
		}
		if out.CurrentMode == "" {
			out.CurrentMode = c.modes.CurrentModeID
		}
	}
	return out
}

// sessModeOptionIndex 返回 mode 配置项的下标：category 为 mode 的第一项，没有时取 id 为 mode 的一项；都没有时返回 -1。
func sessModeOptionIndex(options []ConfigOption) int {
	for i := range options {
		if options[i].Category == ConfigCategoryMode {
			return i
		}
	}
	for i := range options {
		if options[i].ID == ConfigIDMode {
			return i
		}
	}
	return -1
}

// setCatalogLocked 以 session/new 或 session/load 的响应替换会话的目录，并记为最近一次的目录。
func (m *SessionManager) setCatalogLocked(s *sessState, modes *SessionModes, options []ConfigOption) {
	c := sessCatalog{ok: true, modes: sessCloneModes(modes), options: sessCloneOptions(options)}
	s.catalog = c
	m.latest = c
}

// applyCatalogUpdateLocked 把 config_option_update（完整的 configOptions 列表）或 current_mode_update 并入会话的
// 目录（需求 13.4），返回目录或当前选择是否因此改变。其他更新返回 false。
func (m *SessionManager) applyCatalogUpdateLocked(s *sessState, u SessionUpdate) bool {
	var next sessCatalog
	switch u.SessionUpdate {
	case UpdateConfigOption:
		if u.ConfigOptions == nil {
			return false
		}
		next = sessCatalog{ok: true, modes: s.catalog.modes, options: sessCloneOptions(u.ConfigOptions)}
	case UpdateCurrentMode:
		if u.CurrentModeID == "" {
			return false
		}
		next = sessCatalog{ok: true, modes: sessCloneModes(s.catalog.modes), options: sessCloneOptions(s.catalog.options)}
		if next.modes == nil {
			next.modes = &SessionModes{}
		}
		next.modes.CurrentModeID = u.CurrentModeID
		if i := sessModeOptionIndex(next.options); i >= 0 {
			next.options[i].CurrentValue = u.CurrentModeID
		}
	default:
		return false
	}
	prev := s.catalog
	s.catalog = next
	m.latest = next
	return !prev.ok || !sessCatalogEqual(prev.derive(), next.derive())
}

func sessCatalogEqual(a, b OptionCatalog) bool { return reflect.DeepEqual(a, b) }

func sessCloneOption(o *ConfigOption) *ConfigOption {
	c := *o
	c.Options = slices.Clone(o.Options)
	return &c
}

func sessCloneOptions(list []ConfigOption) []ConfigOption {
	out := slices.Clone(list)
	for i := range out {
		out[i].Options = slices.Clone(out[i].Options)
	}
	return out
}

func sessCloneModes(modes *SessionModes) *SessionModes {
	if modes == nil {
		return nil
	}
	c := *modes
	c.AvailableModes = slices.Clone(modes.AvailableModes)
	return &c
}
