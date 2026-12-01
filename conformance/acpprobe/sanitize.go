package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 本文件实现 sanitize 子命令：把探针输出目录中的原始记录脱敏后写成 Fake_ACP_Agent 的夹具，
// 并检查夹具与指定文件中不含会话 ID、会话标题、本机路径、用户名、主机名、邮箱与令牌。

const (
	projectPlaceholder   = "/workspace/project"
	timePlaceholder      = "2026-01-01T00:00:00.000Z"
	requestIDPlaceholder = "00000000-0000-4000-8000-000000000000"
)

// requestIDRe 匹配错误信息中的服务端请求 ID（与账号关联，夹具中换成占位）。
var requestIDRe = regexp.MustCompile(`(?i)(request id:\s*)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func runSanitize(args []string) int {
	fs := flag.NewFlagSet("acpprobe sanitize", flag.ContinueOnError)
	in := fs.String("in", "", "探针输出目录（含 exchanges.json 与 private.json）")
	fixtures := fs.String("fixtures", "", "脱敏夹具的写入目录，例如 conformance/fakeacp/testdata；留空时只做检查")
	var checks multiFlag
	fs.Var(&checks, "check", "额外检查是否含隐私数据的文件，可重复指定")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *in == "" {
		say("错误：缺少 -in 参数")
		return exitUsage
	}
	var pm privateMarkers
	var exchanges []*exchange
	var stderr map[string][]string
	if err := readJSON(filepath.Join(*in, "private.json"), &pm); err != nil {
		say("错误：%v", err)
		return exitFailed
	}
	if err := readJSON(filepath.Join(*in, "exchanges.json"), &exchanges); err != nil {
		say("错误：%v", err)
		return exitFailed
	}
	if err := readJSON(filepath.Join(*in, "stderr.json"), &stderr); err != nil {
		say("错误：%v", err)
		return exitFailed
	}
	findingsRaw, err := os.ReadFile(filepath.Join(*in, "findings.json"))
	if err != nil {
		say("错误：%v", err)
		return exitFailed
	}
	findings := asMap(decodeAny(findingsRaw))

	z := newSanitizer(pm)
	z.addTitleChecks(exchanges)
	files, err := z.buildFixtures(exchanges, stderr, findings)
	if err != nil {
		say("错误：%v", err)
		return exitFailed
	}
	// 键路径清单（不含取值）写回输出目录，供人工整理 CONTRACT.md。
	_ = os.WriteFile(filepath.Join(*in, "keypaths.txt"), z.dumpKeyPaths(exchanges), 0o600)

	// 观察结果的脱敏副本写回输出目录（仓库之外），供人工整理 CONTRACT.md。
	sf, err := encodeJSON(z.value(findings, walkCtx{}))
	if err == nil {
		_ = os.WriteFile(filepath.Join(*in, "findings.sanitized.json"), sf, 0o600)
		for _, p := range z.check(sf) {
			say("提示：findings.sanitized.json 仍含疑似隐私数据（%s），整理文档时注意", p)
		}
	}

	// 夹具先写一份预览到输出目录（仓库之外），检查不通过时便于按行号排查。
	preview := filepath.Join(*in, "fixtures-preview")
	if err := os.MkdirAll(preview, 0o700); err == nil {
		for name, b := range files {
			_ = os.WriteFile(filepath.Join(preview, name), b, 0o600)
		}
	}

	problems := 0
	for _, name := range sortedKeys(files) {
		for _, p := range z.check(files[name]) {
			say("夹具 %s 含疑似隐私数据：%s", name, p)
			problems++
		}
	}
	for _, f := range checks {
		b, err := os.ReadFile(f)
		if err != nil {
			say("错误：无法读取 %s：%v", f, err)
			problems++
			continue
		}
		for _, p := range z.check(b) {
			say("文件 %s 含疑似隐私数据：%s", f, p)
			problems++
		}
	}
	if problems > 0 {
		say("检查未通过，未写出夹具")
		return exitFailed
	}
	if *fixtures != "" {
		if err := os.MkdirAll(*fixtures, 0o755); err != nil {
			say("错误：%v", err)
			return exitFailed
		}
		for _, name := range sortedKeys(files) {
			if err := os.WriteFile(filepath.Join(*fixtures, name), files[name], 0o644); err != nil {
				say("错误：%v", err)
				return exitFailed
			}
		}
		say("已写出 %d 个脱敏夹具", len(files))
	}
	say("隐私检查通过")
	return exitOK
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("无法读取 %s：%w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("无法解析 %s：%w", filepath.Base(path), err)
	}
	return nil
}

// encodeJSON 以两空格缩进编码，不转义 <、>、&，行尾为 LF。
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type rule struct {
	re   *regexp.Regexp
	repl string
}

type checkRule struct {
	name string
	re   *regexp.Regexp
}

type sanitizer struct {
	pm        privateMarkers
	ids       map[string]string // 小写的真实会话 ID → 占位 ID
	nextID    int
	idRe      *regexp.Regexp
	pathRules []rule
	generic   []rule
	checks    []checkRule
}

var (
	uuidRe  = regexp.MustCompile(`^(?:[a-z]{1,8}_)?[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	tokenRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,47}$`)
	krnRe   = regexp.MustCompile(`^krn:[A-Za-z0-9:._/-]+$`)
	timeRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`)
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	jwtRe   = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	arnRe   = regexp.MustCompile(`arn:aws[a-z-]*:[^\s"'<>]+`)
	oauthRe = regexp.MustCompile(`(?i)https?://[^\s"'<>]*(?:oauth|authorize|access_token|refresh_token|code=)[^\s"'<>]*`)
	winUser = regexp.MustCompile(`(?i)\b[a-z]:[\\/]+users[\\/]+[^\\/\s"'<>]+`)
	macUser = regexp.MustCompile(`/Users/[^/\s"'<>]+`)
	nixUser = regexp.MustCompile(`/home/[^/\s"'<>]+`)
	b64Re   = regexp.MustCompile(`^[A-Za-z0-9+/=\s]{512,}$`)
	// accountIDRe 匹配独立的 12 位数字（AWS 账号 ID 的形状）；占位 UUID 中以连字符相连的数字段不算。
	accountIDRe = regexp.MustCompile(`(?:^|[^0-9A-Za-z_-])[0-9]{12}(?:[^0-9A-Za-z_-]|$)`)
)

// fixtureScenarios 是按场景分组的夹具及其说明；其余夹具按方法名分组。
var fixtureScenarios = map[string]string{
	"session_prompt_end_turn":         "autopilot 为 off 时的成功 Turn：工具调用、审批（一次性允许）与 end_turn；审批待处理期间另一个进程加载同一会话",
	"session_prompt_cancelled":        "收到首个 agent_message_chunk 后发送 session/cancel，Turn 以 cancelled 结束",
	"session_prompt_image":            "带 8x8 纯色 PNG 图片内容块的 prompt",
	"session_load_during_turn":        "Turn 进行中（审批待处理或正在输出）由另一个 kiro-cli 进程加载同一会话",
	"kiro_session_history_with_turns": "完成过 Turn 的会话的历史，含分页",
	"kiro_session_history_unloaded":   "在没有加载该会话的 kiro-cli 进程中读取历史",
	"session_prompt_reply":            "不用工具的最小 Turn（为带游标的历史读取与冲突测试准备）",
	"session_prompt_held_elsewhere":   "会话被另一个 kiro-cli 进程持有时加载、重命名并发送 prompt",
	"session_load_replay_limit":       "全新进程以 _meta.kiro.replayLimit 加载完成过 Turn 的会话，响应带 _meta.replayWindow",
	"session_steer":                   "审批待处理时持有会话的进程调用一次 _session/steer（未公布时也调用，只为记录形状）",
	"session_lease_probe":             "用需要写入租约的 _session/steer/clear 探测会话占用：非持有方被拒，持有方 session/close 之后可以取得占用；另含非持有方的 session/set_config_option",
}

// placeholderID 生成与真实 ID 同样格式的占位 ID：保留形如 sess_ 的前缀，其余写成 UUID 形状的编号。
func placeholderID(n int, real string) string {
	prefix := ""
	if i := strings.Index(real, "_"); i > 0 && i <= 8 {
		prefix = real[:i+1]
	}
	return fmt.Sprintf("%s%08d-0000-4000-8000-%012d", prefix, n, n)
}

// pathRegex 把一个绝对路径变成不区分大小写、两种分隔符都匹配的正则。
func pathRegex(p string) *regexp.Regexp {
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' })
	if len(parts) == 0 {
		return nil
	}
	quoted := make([]string, len(parts))
	for i, s := range parts {
		quoted[i] = regexp.QuoteMeta(s)
	}
	prefix := `(?:\\\\\?\\)?`
	if strings.HasPrefix(p, "/") {
		prefix = `/`
	}
	return regexp.MustCompile(`(?i)` + prefix + strings.Join(quoted, `[\\/]+`))
}

func uniqNonEmpty(values ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if v != "" && !seen[strings.ToLower(v)] {
			seen[strings.ToLower(v)] = true
			out = append(out, v)
		}
	}
	return out
}

func newSanitizer(pm privateMarkers) *sanitizer {
	z := &sanitizer{pm: pm, ids: map[string]string{}, nextID: 2}
	// 会话 ID：A、B 用固定占位，其余按排序编号。
	labels := map[string]int{"A": 1, "B": 2}
	for _, id := range sortedKeys(pm.OwnedSessions) {
		if n, ok := labels[pm.OwnedSessions[id]]; ok {
			z.ids[strings.ToLower(id)] = placeholderID(n, id)
		} else {
			z.nextID++
			z.ids[strings.ToLower(id)] = placeholderID(z.nextID, id)
		}
	}
	seen := append([]string(nil), pm.SeenSessionIDs...)
	sort.Strings(seen)
	for _, id := range seen {
		if _, ok := z.ids[strings.ToLower(id)]; !ok {
			z.nextID++
			z.ids[strings.ToLower(id)] = placeholderID(z.nextID, id)
		}
	}
	z.rebuildIDRegex()

	// 路径：先替换一次性项目目录，再替换系统临时目录与家目录（项目目录在临时目录中，临时目录在家目录中）。
	for _, d := range uniqNonEmpty(pm.ProjectDir, pm.ProjectDirLong) {
		if re := pathRegex(d); re != nil {
			z.pathRules = append(z.pathRules, rule{re, projectPlaceholder})
		}
	}
	for _, d := range uniqNonEmpty(pm.TempDir, pm.TempDirLong) {
		if re := pathRegex(d); re != nil {
			z.pathRules = append(z.pathRules, rule{re, "<临时目录>"})
		}
	}
	for _, d := range uniqNonEmpty(pm.HomeDir, pm.HomeDirLong) {
		if re := pathRegex(d); re != nil {
			z.pathRules = append(z.pathRules, rule{re, "~"})
		}
	}
	z.generic = []rule{
		{winUser, "~"},
		{macUser, "~"},
		{nixUser, "~"},
		{jwtRe, "<令牌已脱敏>"},
		{arnRe, "arn:aws:<已脱敏>"},
		{oauthRe, "https://example.invalid/<已脱敏>"},
	}

	// 写出前的检查项。
	for _, d := range uniqNonEmpty(pm.ProjectDir, pm.ProjectDirLong) {
		if base := filepath.Base(d); len(base) >= 6 {
			z.checks = append(z.checks, checkRule{"一次性项目目录名", regexp.MustCompile(`(?i)` + regexp.QuoteMeta(base))})
		}
	}
	for _, d := range uniqNonEmpty(pm.HomeDir, pm.HomeDirLong, pm.TempDir, pm.TempDirLong) {
		if re := pathRegex(d); re != nil {
			z.checks = append(z.checks, checkRule{"本机家目录或临时目录路径", re})
		}
	}
	if u := pm.UserName; len(u) >= 3 {
		z.checks = append(z.checks, checkRule{"路径中的用户名", regexp.MustCompile(`(?i)[\\/]` + regexp.QuoteMeta(u) + `(?:[\\/"'\s]|$)`)})
	}
	if h := pm.HostName; len(h) >= 3 {
		z.checks = append(z.checks, checkRule{"主机名", regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(h) + `\b`)})
	}
	for _, cwd := range pm.SeenCwds {
		if strings.EqualFold(cwd, pm.ProjectDir) || strings.EqualFold(cwd, pm.ProjectDirLong) {
			continue
		}
		if re := pathRegex(cwd); re != nil && len(cwd) >= 4 {
			z.checks = append(z.checks, checkRule{"真实会话的工作目录", re})
		}
	}
	z.checks = append(z.checks,
		checkRule{"Windows 用户目录路径", regexp.MustCompile(`(?i)\b[a-z]:[\\/]+users[\\/]+[a-z0-9]`)},
		checkRule{"macOS 用户目录路径", regexp.MustCompile(`/Users/[A-Za-z0-9]`)},
		checkRule{"Linux 用户目录路径", regexp.MustCompile(`/home/[a-z0-9]`)},
		checkRule{"令牌", jwtRe},
		checkRule{"疑似 AWS 账号 ID", accountIDRe},
	)
	return z
}

// addTitleChecks 为真实会话的标题添加检查项。探针会话的标题（自动生成的标题与重命名后的标题）
// 不是隐私，先从交互记录中收集出来排除，避免默认标题与真实会话重名时误报。
func (z *sanitizer) addTitleChecks(exchanges []*exchange) {
	ownedTitles := map[string]bool{renameTitle: true, renameTitleUnloaded: true, renameTitleHeld: true}
	for _, ex := range exchanges {
		switch ex.Method {
		case "session/new", "session/load", "_kiro/session/history", "_kiro/session/rename":
			// 这些结果只涉及探针自己的会话，其中出现的标题（例如默认标题）都不是隐私。
			walkLeaves(decodeAny(ex.Result), "", func(p string, leaf any) {
				if lastSeg(p) == "title" {
					ownedTitles[strings.TrimSpace(asString(leaf))] = true
				}
			})
		}
		if ex.Method == "session/list" {
			for _, e := range asSlice(asMap(decodeAny(ex.Result))["sessions"]) {
				m := asMap(e)
				if _, own := z.pm.OwnedSessions[asString(m["sessionId"])]; own {
					ownedTitles[strings.TrimSpace(asString(m["title"]))] = true
				}
			}
		}
		for _, raw := range ex.Inbound {
			params := asMap(asMap(decodeAny(raw))["params"])
			if _, own := z.pm.OwnedSessions[asString(params["sessionId"])]; !own {
				continue
			}
			if t := asString(path(params, "update", "title")); t != "" {
				ownedTitles[strings.TrimSpace(t)] = true
			}
		}
	}
	for _, t := range z.pm.SeenTitles {
		if ownedTitles[strings.TrimSpace(t)] {
			continue
		}
		z.checks = append(z.checks, checkRule{"真实会话的标题", regexp.MustCompile(regexp.QuoteMeta(t))})
		if enc, err := json.Marshal(t); err == nil && string(enc[1:len(enc)-1]) != t {
			z.checks = append(z.checks, checkRule{"真实会话的标题", regexp.MustCompile(regexp.QuoteMeta(string(enc[1 : len(enc)-1])))})
		}
	}
}

func (z *sanitizer) rebuildIDRegex() {
	if len(z.ids) == 0 {
		z.idRe = nil
		return
	}
	keys := sortedKeys(z.ids)
	// 长的在前，避免前缀相同的 ID 只替换一半。
	sort.SliceStable(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = regexp.QuoteMeta(k)
	}
	z.idRe = regexp.MustCompile(`(?i)` + strings.Join(quoted, "|"))
}

// mapID 返回会话 ID 的占位值，遇到新的 ID 时分配新的占位。
func (z *sanitizer) mapID(id string) string {
	key := strings.ToLower(id)
	if ph, ok := z.ids[key]; ok {
		return ph
	}
	z.nextID++
	z.ids[key] = placeholderID(z.nextID, id)
	z.rebuildIDRegex()
	return z.ids[key]
}

// str 对一个字符串做路径、会话 ID、邮箱、令牌、ARN 与授权 URL 的替换。
func (z *sanitizer) str(s string) string {
	for _, r := range z.pathRules {
		s = r.re.ReplaceAllLiteralString(s, r.repl)
	}
	for _, r := range z.generic {
		s = r.re.ReplaceAllLiteralString(s, r.repl)
	}
	if z.idRe != nil {
		s = z.idRe.ReplaceAllStringFunc(s, func(m string) string { return z.ids[strings.ToLower(m)] })
	}
	s = requestIDRe.ReplaceAllString(s, "${1}"+requestIDPlaceholder)
	s = emailRe.ReplaceAllStringFunc(s, func(m string) string {
		if isExampleEmail(m) {
			return m
		}
		return "user@example.com"
	})
	return s
}

func isExampleEmail(m string) bool {
	lower := strings.ToLower(m)
	return strings.HasSuffix(lower, "@example.com") || strings.HasSuffix(lower, ".invalid")
}

// walkCtx 记录正在脱敏的值所处的位置，用来决定正文与标题的占位文字。
type walkCtx struct {
	method   string
	inParams bool
	update   string
	steer    bool // 所在的 update 的 _meta.kiro.source 为 steer（经 _session/steer 投递、持久化为用户消息的引导消息）
}

func textPlaceholder(c walkCtx) string {
	switch c.update {
	case "agent_message_chunk":
		return "<占位：助手回复片段>"
	case "agent_thought_chunk":
		return "<占位：思考片段>"
	case "user_message_chunk":
		if c.steer {
			return "<占位：引导消息>"
		}
		return "<占位：用户消息>"
	case "tool_call", "tool_call_update":
		return "<占位：工具输出>"
	}
	if c.method == "session/prompt" && c.inParams {
		return "<占位：用户消息>"
	}
	return "<占位：正文>"
}

func isString(v any) bool {
	_, ok := v.(string)
	return ok
}

// value 递归脱敏：正文、会话标题、引导消息、文件内容与分页游标替换为占位值，其余字符串做 str 替换。
func (z *sanitizer) value(v any, c walkCtx) any {
	switch t := v.(type) {
	case map[string]any:
		cc := c
		if u := asString(t["sessionUpdate"]); u != "" {
			cc.update = u
			cc.steer = asString(path(t, "_meta", "kiro", "source")) == "steer"
		}
		// 命令目录可能含用户自定义的提示与说明，只保留结构与简单的命令名。
		if asString(t["sessionUpdate"]) == "available_commands_update" {
			return z.skeleton(t, "", 0, skelTokens)
		}
		_, hasSessionID := t["sessionId"]
		sessionTitle := hasSessionID || asString(t["sessionUpdate"]) == "session_info_update"
		renameParams := c.method == "_kiro/session/rename" && c.inParams && hasSessionID
		out := make(map[string]any, len(t))
		for k, child := range t {
			switch {
			case k == "text" && asString(t["type"]) == "text" && child == "":
				// 空文本（例如引导消息的边界标记）原样保留：它不含正文，保留空值才能看出形状。
				out[k] = ""
			case k == "text" && asString(t["type"]) == "text" && isString(child):
				out[k] = textPlaceholder(cc)
			case (k == "oldText" || k == "newText") && isString(child):
				out[k] = "<占位：文件内容>"
			case k == "title" && (sessionTitle || renameParams || cc.update == "session_info_update") && isString(child):
				// session_info_update 的 _meta.kiro.title 与 focus.title 也是会话标题。
				out[k] = "<占位：会话标题>"
			case k == "title" && !c.inParams && (c.method == "session/new" || c.method == "session/load") && cc.update == "" && isString(child):
				// session/new 与 session/load 结果 _meta 中的 title 是会话标题。
				out[k] = "<占位：会话标题>"
			case k == "requestId" && isString(child):
				out[k] = requestIDPlaceholder
			case k == "requestIds" && asSlice(child) != nil:
				// 服务端请求 ID 与账号关联，逐个换成占位。
				ids := make([]any, len(asSlice(child)))
				for i := range ids {
					ids[i] = requestIDPlaceholder
				}
				out[k] = ids
			case k == "name" && renameParams && isString(child):
				out[k] = "<占位：会话标题>"
			case k == "message" && c.method == "_session/steer" && c.inParams && isString(child):
				out[k] = "<占位：引导消息>"
			case k == "content" && cc.update == "session_info_update" && isString(child):
				// steering_queued 等 session_info_update 在 _meta.kiro.content 中带引导消息原文。
				if strings.HasPrefix(asString(t["kind"]), "steering") {
					out[k] = "<占位：引导消息>"
				} else {
					out[k] = "<占位：正文>"
				}
			case k == "nextCursor" && isString(child) && child != "":
				out[k] = "<占位：分页游标>"
			case k == "data" && isString(child) && (asString(t["type"]) == "image" || b64Re.MatchString(asString(child))):
				// 图片内容块的数据一律写作占位（插件的事件与历史也不得携带图片数据）。
				out[k] = "<占位：base64 数据>"
			default:
				out[k] = z.value(child, cc)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = z.value(child, c)
		}
		return out
	case string:
		return z.str(t)
	default:
		return t
	}
}

// skelMode 决定 skeleton 保留哪些字符串。
type skelMode int

const (
	skelStrict skelMode = iota // 只保留枚举键的取值与 krn
	skelTokens                 // 另保留简单的小写标记（例如 on、off、模型 ID、命令名）
)

// skeletonArrayLimit 是合成结构时每个数组最多保留的元素数。
const skeletonArrayLimit = 3

// skeleton 把不属于探针会话的数据（真实会话条目、_kiro/* 通知、配置状态等）变成只保留结构
// 与枚举取值的合成数据：会话 ID 换成占位 ID，路径、标题、时间与其他字符串换成占位值。
func (z *sanitizer) skeleton(v any, key string, n int, mode skelMode) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			out[k] = z.skeleton(child, k, n, mode)
		}
		return out
	case []any:
		limit := len(t)
		if limit > skeletonArrayLimit {
			limit = skeletonArrayLimit
		}
		out := make([]any, limit)
		for i := 0; i < limit; i++ {
			out[i] = z.skeleton(t[i], key, n, mode)
		}
		return out
	case string:
		switch {
		case key == "krn" && krnRe.MatchString(t):
			// 只保留 Kiro 内置资源与设置项的 krn；用户或工作区资源的 krn 含自定义名称，写作占位。
			if strings.HasPrefix(t, "krn:kiro-agent-defaults::") || strings.HasPrefix(t, "krn:::setting/") {
				return t
			}
			return "<占位：krn>"
		case enumKeys[key] && enumValue(t) == t:
			return t
		case key == "sessionId" || key == "parentSessionId" || key == "ownerSessionId" || uuidRe.MatchString(t):
			return z.mapID(t)
		case key == "cwd" || key == "workspaceRoot":
			return fmt.Sprintf("/workspace/example-%d", n)
		case key == "title":
			return "<占位：会话标题>"
		case timeRe.MatchString(t):
			return timePlaceholder
		case mode == skelTokens && tokenRe.MatchString(t):
			return t
		default:
			return "<占位>"
		}
	default:
		return t
	}
}

// schemaKeyRe 匹配像协议字段名的键；不匹配的键（路径、ID、名称等数据）写作占位。
var schemaKeyRe = regexp.MustCompile(`^[a-z_][A-Za-z0-9_]{0,31}$`)

func typePlaceholder(v any) any {
	switch t := v.(type) {
	case string:
		return "<字符串>"
	case []any:
		return fmt.Sprintf("<数组，%d 项>", len(t))
	case map[string]any:
		return "<对象>"
	default:
		return t
	}
}

// skeletonMessage 处理 _kiro/* 通知：插件应忽略它们，夹具只保留方法名、顶层参数键与取值类型。
// _kiro/sessions/changed 与会话目录相关，额外保留结构与简单取值（会话 ID 换成占位）。
func (z *sanitizer) skeletonMessage(m map[string]any) map[string]any {
	out := map[string]any{"jsonrpc": m["jsonrpc"], "method": m["method"]}
	if id, ok := m["id"]; ok {
		out["id"] = id
	}
	if asString(m["method"]) == "_kiro/sessions/changed" {
		out["params"] = z.skeleton(m["params"], "", 0, skelTokens)
		return out
	}
	params, isMap := m["params"].(map[string]any)
	if !isMap {
		if m["params"] != nil {
			out["params"] = typePlaceholder(m["params"])
		}
		return out
	}
	sp := map[string]any{}
	for i, k := range sortedKeys(params) {
		v := params[k]
		key := k
		if !schemaKeyRe.MatchString(k) {
			key = fmt.Sprintf("<键%d>", i+1)
		}
		switch {
		case k == "sessionId" && isString(v):
			sp[key] = z.mapID(asString(v))
		case enumKeys[k] && isString(v) && enumValue(asString(v)) == asString(v):
			sp[key] = v
		default:
			sp[key] = typePlaceholder(v)
		}
	}
	out["params"] = sp
	out["_fixtureNote"] = "插件应忽略此类通知；参数只保留顶层键与取值类型"
	return out
}

// dumpKeyPaths 按方法列出请求、结果、错误、更新与通知中出现过的键路径与类型（不含取值），
// 写入输出目录供人工整理 CONTRACT.md。看起来像数据的键写作 <键>。
func (z *sanitizer) dumpKeyPaths(exchanges []*exchange) []byte {
	groups := map[string]map[string]struct{}{}
	add := func(group string, v any) {
		if v == nil {
			return
		}
		g := groups[group]
		if g == nil {
			g = map[string]struct{}{}
			groups[group] = g
		}
		walkLeaves(z.renameKeys(v), "", func(p string, leaf any) { g[p+":"+jsonType(leaf)] = struct{}{} })
	}
	for _, ex := range exchanges {
		if ex.Method != "" && ex.Kind != "background" {
			if len(ex.Params) > 0 {
				add(ex.Kind+" 请求 "+ex.Method, decodeAny(ex.Params))
			}
			if len(ex.Result) > 0 {
				add(ex.Kind+" 结果 "+ex.Method, decodeAny(ex.Result))
			}
			if ex.Error != nil {
				add("错误 "+ex.Method, map[string]any{"code": ex.Error.Code, "message": ex.Error.Message, "data": decodeAny(ex.Error.Data)})
			}
		}
		for _, raw := range ex.Inbound {
			m := asMap(decodeAny(raw))
			method := asString(m["method"])
			switch {
			case method == "session/update":
				add("更新 "+asString(path(m, "params", "update", "sessionUpdate")), m["params"])
			case m["id"] != nil:
				add("入站请求 "+method, m["params"])
			default:
				add("通知 "+method, m["params"])
			}
		}
	}
	var b strings.Builder
	for _, g := range sortedKeys(groups) {
		fmt.Fprintf(&b, "## %s\n", g)
		for _, p := range sortedKeys(groups[g]) {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	return []byte(b.String())
}

// renameKeys 复制一个值，把不像协议字段名的键替换为 <键>。
func (z *sanitizer) renameKeys(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, c := range t {
			key := k
			if !schemaKeyRe.MatchString(k) {
				key = "<键>"
			}
			out[key] = z.renameKeys(c)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, c := range t {
			out[i] = z.renameKeys(c)
		}
		return out
	default:
		return t
	}
}

type fixtureExchange struct {
	Step                       string `json:"step"`
	Proc                       string `json:"proc"`
	Kind                       string `json:"kind"`
	Advertised                 *bool  `json:"advertised,omitempty"`
	Outcome                    string `json:"outcome"`
	ElapsedMs                  int64  `json:"elapsedMs"`
	Request                    any    `json:"request,omitempty"`
	Result                     any    `json:"result,omitempty"`
	Error                      any    `json:"error,omitempty"`
	Notifications              []any  `json:"notifications,omitempty"`
	NotificationsAfterResponse []any  `json:"notificationsAfterResponse,omitempty"`
	Note                       string `json:"note,omitempty"`
}

type fixtureFile struct {
	Method      string            `json:"method"`
	Scenario    string            `json:"scenario,omitempty"`
	Status      string            `json:"status"`
	KiroVersion string            `json:"kiroVersion"`
	Source      string            `json:"source"`
	Exchanges   []fixtureExchange `json:"exchanges"`
}

// fixtureName 返回交互记录所属的夹具文件名：指定了场景夹具时用场景名，否则按方法名。
func fixtureName(ex *exchange) string {
	if ex.Fixture != "" {
		return ex.Fixture + ".json"
	}
	if ex.Kind == "background" || ex.Method == "" {
		return "notifications_background.json"
	}
	return strings.NewReplacer("/", "_").Replace(strings.TrimPrefix(ex.Method, "_")) + ".json"
}

// buildFixtures 按方法把交互记录分组为夹具文件。
func (z *sanitizer) buildFixtures(exchanges []*exchange, stderr map[string][]string, findings map[string]any) (map[string][]byte, error) {
	version := strings.TrimSpace(strings.TrimPrefix(asString(path(findings, "kiro.version", "stdout")), "kiro-cli"))
	sort.SliceStable(exchanges, func(i, j int) bool { return exchanges[i].Seq < exchanges[j].Seq })

	synth := z.synthesizeSessions(exchanges)
	synthAdded := false

	groups := map[string]*fixtureFile{}
	for _, ex := range exchanges {
		if ex.Outcome == "skipped" || ex.Kind == "shutdown" {
			continue
		}
		name := fixtureName(ex)
		g := groups[name]
		if g == nil {
			display := ex.Method
			if ex.Kind == "background" || display == "" {
				display = "（不在任何请求窗口内的通知）"
			}
			g = &fixtureFile{Method: display, Scenario: fixtureScenarios[strings.TrimSuffix(name, ".json")], Status: "已实测", KiroVersion: version, Source: "conformance/acpprobe 对真实 kiro-cli 的实测记录，已脱敏"}
			groups[name] = g
		}
		if g.Method == "（不在任何请求窗口内的通知）" && ex.Kind != "background" && ex.Method != "" {
			// 场景夹具的 method 取第一条请求的方法名。
			g.Method = ex.Method
		}
		fe := fixtureExchange{Step: ex.Step, Proc: ex.Proc, Kind: ex.Kind, Advertised: ex.Advertised, Outcome: ex.Outcome, ElapsedMs: ex.ElapsedMs, Note: z.str(ex.Note)}
		pc := walkCtx{method: ex.Method, inParams: true}
		rc := walkCtx{method: ex.Method}
		if len(ex.Params) > 0 {
			fe.Request = z.value(decodeAny(ex.Params), pc)
		}
		if len(ex.Result) > 0 {
			res := decodeAny(ex.Result)
			switch ex.Method {
			case "session/list":
				res = z.filterList(res, synth, !synthAdded)
				synthAdded = true
				fe.Result = z.value(res, rc)
			case "_kiro/configuration/getState":
				// 配置状态含用户设置，只保留结构、krn 与简单取值。
				fe.Result = z.skeleton(res, "", 0, skelTokens)
			default:
				fe.Result = z.value(res, rc)
			}
		}
		if ex.Error != nil {
			fe.Error = z.value(map[string]any{"code": ex.Error.Code, "message": ex.Error.Message, "data": decodeAny(ex.Error.Data)}, rc)
		}
		tail := len(ex.Inbound)
		if ex.TailFrom != nil && *ex.TailFrom <= len(ex.Inbound) {
			tail = *ex.TailFrom
		}
		for i, raw := range ex.Inbound {
			msg := decodeAny(raw)
			var sv any
			if mm := asMap(msg); strings.HasPrefix(asString(mm["method"]), "_kiro/") {
				// _kiro/* 通知描述用户环境（MCP、steering、powers、工具、会话目录等），只保留结构。
				sv = z.skeletonMessage(mm)
			} else {
				sv = z.value(msg, walkCtx{method: asString(mm["method"]), inParams: true})
			}
			if i < tail {
				fe.Notifications = append(fe.Notifications, sv)
			} else {
				fe.NotificationsAfterResponse = append(fe.NotificationsAfterResponse, sv)
			}
		}
		g.Exchanges = append(g.Exchanges, fe)
	}

	files := map[string][]byte{}
	for name, g := range groups {
		b, err := encodeJSON(g)
		if err != nil {
			return nil, err
		}
		files[name] = b
	}

	// 进程生命周期：关闭 stdin 后的退出耗时与 stderr（去重，至多 40 行）。
	life := map[string]any{"status": "已实测", "kiroVersion": version, "source": "conformance/acpprobe 对真实 kiro-cli 的实测记录，已脱敏"}
	exits := map[string]any{}
	for k, v := range findings {
		if strings.HasPrefix(k, "exit.") {
			exits[strings.TrimPrefix(k, "exit.")] = v
		}
	}
	life["exitAfterStdinClosed"] = exits
	lines := map[string][]string{}
	for procName, ls := range stderr {
		seen := map[string]bool{}
		for _, l := range ls {
			sl := z.str(l)
			if seen[sl] || len(lines[procName]) >= 40 {
				continue
			}
			seen[sl] = true
			lines[procName] = append(lines[procName], sl)
		}
	}
	life["stderr"] = lines
	b, err := encodeJSON(life)
	if err != nil {
		return nil, err
	}
	files["process_lifecycle.json"] = b
	return files, nil
}

// synthesizeSessions 为非探针会话的每种（来源、状态、模式、执行目标）组合合成一个只含结构的条目。
func (z *sanitizer) synthesizeSessions(exchanges []*exchange) []any {
	var out []any
	seen := map[string]bool{}
	n := 0
	for _, ex := range exchanges {
		if ex.Method != "session/list" || len(ex.Result) == 0 {
			continue
		}
		for _, e := range asSlice(asMap(decodeAny(ex.Result))["sessions"]) {
			m := asMap(e)
			if _, own := z.pm.OwnedSessions[asString(m["sessionId"])]; own {
				continue
			}
			combo := fmt.Sprint(path(m, "_meta", "kiro", "source"), "|", path(m, "_meta", "kiro", "status"), "|",
				path(m, "_meta", "kiro", "agentMode"), "|", path(m, "_meta", "kiro", "executionTarget", "kind"))
			if seen[combo] || len(out) >= 8 {
				continue
			}
			seen[combo] = true
			n++
			out = append(out, z.skeleton(m, "", n, skelStrict))
		}
	}
	return out
}

// filterList 只保留探针会话的条目；第一次调用时附上合成条目并标注。
func (z *sanitizer) filterList(res any, synth []any, addSynth bool) any {
	m := asMap(res)
	if m == nil {
		return res
	}
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	var kept []any
	dropped := 0
	for _, e := range asSlice(m["sessions"]) {
		if _, own := z.pm.OwnedSessions[asString(asMap(e)["sessionId"])]; own {
			kept = append(kept, e)
		} else {
			dropped++
		}
	}
	if addSynth {
		kept = append(kept, synth...)
		out["_fixtureNote"] = fmt.Sprintf("已移除 %d 个真实会话；末尾 %d 个条目按真实条目的字段结构合成，ID、标题、路径与时间均为占位值", dropped, len(synth))
	} else if dropped > 0 {
		out["_fixtureNote"] = fmt.Sprintf("已移除 %d 个真实会话，只保留探针创建的会话", dropped)
	}
	if kept == nil {
		kept = []any{}
	}
	out["sessions"] = kept
	return out
}

// check 返回内容中命中的隐私检查项（类别与行号，不含命中的原文）。
func (z *sanitizer) check(content []byte) []string {
	s := string(content)
	var found []string
	add := func(name string, offset int) {
		line := strings.Count(s[:offset], "\n") + 1
		item := fmt.Sprintf("%s（第 %d 行）", name, line)
		for _, f := range found {
			if f == item {
				return
			}
		}
		found = append(found, item)
	}
	for _, c := range z.checks {
		if loc := c.re.FindStringIndex(s); loc != nil {
			add(c.name, loc[0])
		}
	}
	// idRe 只由真实会话 ID 组成，占位 ID 不会命中。
	if z.idRe != nil {
		if loc := z.idRe.FindStringIndex(s); loc != nil {
			add("真实会话 ID", loc[0])
		}
	}
	for _, loc := range emailRe.FindAllStringIndex(s, -1) {
		if !isExampleEmail(s[loc[0]:loc[1]]) {
			add("邮箱", loc[0])
			break
		}
	}
	// 脱敏后的 ARN 写作 arn:aws:<已脱敏>，不会命中 arnRe。
	if loc := arnRe.FindStringIndex(s); loc != nil {
		add("ARN", loc[0])
	}
	for _, loc := range oauthRe.FindAllStringIndex(s, -1) {
		if !strings.Contains(s[loc[0]:loc[1]], "example.invalid") {
			add("OAuth 授权 URL", loc[0])
			break
		}
	}
	return found
}
