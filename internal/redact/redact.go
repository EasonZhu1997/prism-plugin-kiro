package redact

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// MaxStderrLineRunes 是转写一行 Kiro CLI stderr 时的字符（rune）上限，含截断标记（需求 20.3）。
const MaxStderrLineRunes = 2000

// 替换后的占位文字。占位本身不会再被任何规则匹配，Text 因此是幂等的。
const (
	homePlaceholder    = "~"
	tokenPlaceholder   = "<令牌已删除>"
	authURLPlaceholder = "<授权 URL 已删除>"
	credPlaceholder    = "<凭据已删除>"
	imagePlaceholder   = "<图片数据已删除>"
	base64Placeholder  = "<base64 数据已删除>"
	arnPlaceholder     = "<ARN 已删除>"
	accountPlaceholder = "<账号 ID 已删除>"
	emailPlaceholder   = "<邮箱已删除>"
	truncMarker        = "…（已截断）"
)

// Redactor 对外发文本做脱敏：插件日志、返回 Hub 的错误消息、Diagnostic 文本与转写的 Kiro stderr
// （需求 20.2、20.3、20.4）。nil *Redactor 等同于 Default()。并发安全。
type Redactor struct {
	homes []*regexp.Regexp // 按家目录长度从长到短排列
}

// New 返回以 homeDirs 为用户主目录的 Redactor。空串、相对路径、根目录与只有盘符的路径被忽略；
// 不传任何家目录时只做通用规则（包括 C:\Users\<名称>、/Users/<名称>、/home/<名称> 形式的用户目录）。
func New(homeDirs ...string) *Redactor {
	type entry struct {
		re  *regexp.Regexp
		len int
	}
	var entries []entry
	seen := map[string]bool{}
	for _, h := range homeDirs {
		re := homePattern(h)
		if re == nil {
			continue
		}
		// 规则都不区分大小写，只差大小写的写法是同一个家目录。
		key := strings.ToLower(re.String())
		if seen[key] {
			continue
		}
		seen[key] = true
		entries = append(entries, entry{re, len(h)})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].len > entries[j].len })
	r := &Redactor{}
	for _, e := range entries {
		r.homes = append(r.homes, e.re)
	}
	return r
}

var defaultRedactor = sync.OnceValue(func() *Redactor {
	home, err := os.UserHomeDir()
	if err != nil {
		return New()
	}
	homes := []string{home}
	if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
		homes = append(homes, real)
	}
	return New(homes...)
})

// Default 返回以 os.UserHomeDir（及其解析符号链接后的路径）为家目录的 Redactor，进程内只计算一次。
func Default() *Redactor { return defaultRedactor() }

// Text 用 Default() 脱敏 s。
func Text(s string) string { return Default().Text(s) }

// StderrLine 用 Default() 转写一行 Kiro CLI stderr。
func StderrLine(line string) string { return Default().StderrLine(line) }

// Text 返回脱敏后的 s：用户主目录的绝对路径替换为 ~，并删除图片与其他长 base64 数据、
// OAuth 授权 URL、URL 中的凭据、访问令牌、AWS ARN、邮箱与 12 位的 AWS 账号 ID。
// 换行等字符原样保留。
func (r *Redactor) Text(s string) string {
	if r == nil {
		r = Default()
	}
	if s == "" {
		return s
	}
	// 先删除图片数据：它们最大，删掉后其余规则扫描的文本更短。
	s = dataURLRe.ReplaceAllString(s, "${1}"+imagePlaceholder)
	s = imageBase64Re.ReplaceAllLiteralString(s, imagePlaceholder)
	// 家目录先于 URL 与邮箱处理：用户名里可能有 @（例如 /home/alice@corp.example）。
	for _, re := range r.homes {
		s = replaceBounded(s, re, homePlaceholder, true)
	}
	for _, re := range userDirRes {
		s = replaceBounded(s, re, homePlaceholder, false)
	}
	// URL 先于令牌与邮箱处理，整条授权 URL 一起删除，不留下残余参数。
	s = replaceTrimmed(s, urlRe, redactURL)
	s = replaceTrimmed(s, arnRe, func(string) string { return arnPlaceholder })
	s = replaceSecretValues(s)
	s = bearerRe.ReplaceAllString(s, "${1} "+tokenPlaceholder)
	for _, re := range tokenRes {
		s = re.ReplaceAllLiteralString(s, tokenPlaceholder)
	}
	s = emailRe.ReplaceAllLiteralString(s, emailPlaceholder)
	s = replaceAccountIDs(s)
	s = longBase64Re.ReplaceAllLiteralString(s, base64Placeholder)
	return s
}

// StderrLine 把 Kiro CLI 的一行 stderr 转写为可写入日志的单行文本（需求 20.3）：去掉行尾换行，
// 把无效 UTF-8 换成 U+FFFD，删除终端转义序列，其余控制字符换成空格；然后脱敏，
// 最后按 rune 截断到 MaxStderrLineRunes 以内（含截断标记），不会切坏 UTF-8。
func (r *Redactor) StderrLine(line string) string {
	if r == nil {
		r = Default()
	}
	line = strings.TrimRight(line, "\r\n")
	line = strings.ToValidUTF8(line, "\uFFFD")
	line = ansiRe.ReplaceAllLiteralString(line, "")
	line = flattenControls(line)
	line = r.Text(line)
	return truncateRunes(line, MaxStderrLineRunes)
}

// ---- 家目录与用户目录 ----

// homePattern 把一个绝对的家目录路径变成正则：不区分大小写，路径分隔符 \ 与 / 都匹配
// （连续多个也算一个，覆盖 JSON 转义后的 \\），Windows 路径另外接受 \\?\ 前缀。
// 边界由 replaceBounded 检查。无法作为家目录的路径返回 nil。
func homePattern(home string) *regexp.Regexp {
	h := strings.TrimSpace(home)
	switch {
	case len(h) >= 8 && strings.EqualFold(h[:8], `\\?\UNC\`):
		h = `\\` + h[8:]
	case strings.HasPrefix(h, `\\?\`):
		h = h[4:]
	}
	parts := strings.FieldsFunc(h, isSep)
	var prefix string
	switch {
	case len(h) >= 2 && h[1] == ':' && isASCIILetter(h[0]):
		if len(parts) < 2 { // 只有盘符
			return nil
		}
		prefix = `(?:[\\/]+\?[\\/]+)?`
	case len(h) >= 2 && isSep(rune(h[0])) && isSep(rune(h[1])):
		if len(parts) < 2 {
			return nil
		}
		prefix = `(?:[\\/]+\?[\\/]+UNC[\\/]+|[\\/]{2,})`
	case strings.HasPrefix(h, "/"):
		if len(parts) < 1 { // 根目录
			return nil
		}
		prefix = `/`
	default: // 相对路径
		return nil
	}
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`(?i)` + prefix + strings.Join(quoted, `[\\/]+`))
}

// dirName 匹配用户目录名：不含分隔符、空白、引号与括号，且不以 . 结尾（句末的句号不算目录名）。
const dirName = `[^\\/\s"'<>|:*?,;()\[\]{}]*[^\\/\s"'<>|:*?,;()\[\]{}.]`

// userDirRes 匹配任意用户的主目录，覆盖家目录未知或与 os.UserHomeDir 写法不同（例如 8.3 短名）的情况。
var userDirRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:[\\/]+\?[\\/]+)?[a-z]:[\\/]+users[\\/]+` + dirName),
	regexp.MustCompile(`(?i)(?:/mnt|/cygdrive)?/[a-z]/users/` + dirName), // WSL、MSYS 与 Cygwin 下的 Windows 用户目录
	regexp.MustCompile(`/Users/` + dirName),
	regexp.MustCompile(`/home/` + dirName),
}

// replaceBounded 把 re 的匹配替换为 repl，只接受前一个字符不是路径名字符的匹配；
// trailing 为 true 时还要求匹配之后是分隔符、结尾或非路径名字符（句末的 . 也算结尾）。
// 被拒的匹配从其起点的下一个字符继续查找，不会漏掉重叠的候选。
func replaceBounded(s string, re *regexp.Regexp, repl string, trailing bool) string {
	var b strings.Builder
	last, pos := 0, 0
	for pos < len(s) {
		loc := re.FindStringIndex(s[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		if end > start && (start == 0 || !isNameByte(s[start-1])) && (!trailing || trailingBoundary(s, end)) {
			b.WriteString(s[last:start])
			b.WriteString(repl)
			last, pos = end, end
			continue
		}
		_, size := utf8.DecodeRuneInString(s[start:])
		pos = start + size
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func trailingBoundary(s string, end int) bool {
	if end >= len(s) {
		return true
	}
	switch c := s[end]; {
	case c == '\\' || c == '/':
		return true
	case c == '.':
		return end+1 >= len(s) || !isNameByte(s[end+1])
	default:
		return !isNameByte(c)
	}
}

// isNameByte 报告 c 是否是会延续路径名的 ASCII 字符。非 ASCII 字符不算，
// 这样紧贴中文的路径（例如“找不到C:\Users\alice\x”）也会被替换。
func isNameByte(c byte) bool {
	return isASCIILetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '~'
}

func isASCIILetter(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }

func isSep(r rune) bool { return r == '\\' || r == '/' }

// ---- URL ----

// urlRe 匹配 http(s) URL；遇到空白、引号、尖括号、反引号或非 ASCII 字符（例如紧随的中文标点）即结束。
// 不区分大小写只作用于协议名：(?i) 作用于含非 ASCII 区间的否定字符类时，会因大小写折叠
// （ſ→s、K→k）把 s、k 也排除在外。
var urlRe = regexp.MustCompile(`\b(?i:https?)://[^\s"'<>\x60\x{80}-\x{10FFFF}]+`)

// authURLMarkers 出现在 URL 任意位置即视为授权 URL：OAuth 端点，以及暴露组织身份的
// IAM Identity Center 门户（*.awsapps.com，包括设备授权页）。
var authURLMarkers = []string{"oauth", "authorize", "awsapps.com"}

// authParams 是 OAuth 授权、设备授权、隐式流回调与预签名 URL 的参数名（小写）。
var authParams = map[string]bool{
	"client_id": true, "client_secret": true, "redirect_uri": true, "response_type": true,
	"code": true, "code_challenge": true, "code_verifier": true, "state": true, "nonce": true,
	"user_code": true, "device_code": true, "login_hint": true, "id_token_hint": true, "assertion": true,
	"access_token": true, "refresh_token": true, "id_token": true, "token": true, "password": true,
	"x-amz-security-token": true, "x-amz-signature": true, "x-amz-credential": true, "signature": true, "sig": true,
}

// redactURL 把授权 URL 整条替换为占位；其他 URL 只删除 user:password@ 形式的凭据。
func redactURL(u string) string {
	if isAuthURL(u) {
		return authURLPlaceholder
	}
	i := strings.Index(u, "://") + len("://")
	authority := u[i:]
	if j := strings.IndexAny(authority, "/?#"); j >= 0 {
		authority = authority[:j]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		return u[:i] + credPlaceholder + u[i+at:]
	}
	return u
}

func isAuthURL(u string) bool {
	lower := strings.ToLower(u)
	for _, m := range authURLMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	q := strings.IndexAny(lower, "?#")
	if q < 0 {
		return false
	}
	for _, part := range strings.FieldsFunc(lower[q:], func(r rune) bool {
		return r == '?' || r == '&' || r == '#' || r == ';' || r == '/'
	}) {
		if name, _, ok := strings.Cut(part, "="); ok && authParams[name] {
			return true
		}
	}
	return false
}

// replaceTrimmed 对 re 的每个匹配去掉末尾的标点（通常属于句子而非 URL 或 ARN）后交给 fn 替换。
func replaceTrimmed(s string, re *regexp.Regexp, fn func(string) string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		core := strings.TrimRight(m, ".,;:!?)]}")
		if core == "" {
			return m
		}
		return fn(core) + m[len(core):]
	})
}

// ---- ARN、令牌、邮箱与账号 ID ----

// arnRe 匹配 AWS ARN（含 aws-cn、aws-us-gov 分区），例如 Kiro 的 profile ARN，其中带有 AWS 账号 ID。
var arnRe = regexp.MustCompile(`\b(?i:arn:aws[a-z-]*):[^\s"'<>\x60\x{80}-\x{10FFFF}]+`)

// secretKVRe 匹配“密钥名 分隔符 值”：key=value、key: value、"key":"value" 与 JSON 字符串中转义的 \"key\":\"value\"。
// 第 3 组是值；Authorization 头的值可以带 Bearer 或 Basic 方案名。
var secretKVRe = regexp.MustCompile(`(?i)\b((?:aws[_-]?)?(?:access|refresh|id|session|auth|bearer)[_-]?token|x[_-]amz[_-]security[_-]token|token|client[_-]?secret|(?:aws[_-]?)?secret[_-]?(?:access[_-]?)?key|x[_-]api[_-]key|api[_-]?key|pass(?:word|wd)|(?:proxy[_-])?authorization|(?:set[_-])?cookie)\b(["'\\]*\s*[:=]\s*)("(?:[^"\\]|\\.)*"?|'[^']*'?|\\+"[^"\\]*\\+"|(?:(?:bearer|basic)\s+)?[^\s"'\x60,;&{}\[\]()\\]+)`)

// bearerRe 匹配不在 Authorization 键之后的 Bearer 令牌；令牌至少 20 个字符，避免误伤普通英文。
var bearerRe = regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=-]{20,}`)

// tokenRes 匹配有固定形状的令牌：JWT、AWS 访问密钥 ID、AWS SSO OIDC 令牌（aoa/aor 前缀）与 GitHub 令牌。
var tokenRes = []*regexp.Regexp{
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}(?:\.[A-Za-z0-9_-]+)*`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`\bao[ar][A-Za-z0-9+/=:_-]{40,}`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})`),
}

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)

var digitsRe = regexp.MustCompile(`[0-9]+`)

// replaceSecretValues 把 secretKVRe 匹配到的值换成占位，保留键、分隔符与引号。
func replaceSecretValues(s string) string {
	locs := secretKVRe.FindAllStringSubmatchIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		vs, ve := loc[6], loc[7]
		b.WriteString(s[last:vs])
		b.WriteString(secretValue(s[vs:ve]))
		last = ve
	}
	b.WriteString(s[last:])
	return b.String()
}

func secretValue(v string) string {
	switch {
	case v[0] == '"' || v[0] == '\'':
		inner := strings.TrimSuffix(v[1:], v[:1])
		if isPlaceholder(inner) {
			return v
		}
		return v[:1] + tokenPlaceholder + v[:1]
	case v[0] == '\\':
		lead := v[:strings.IndexByte(v, '"')+1]
		if isPlaceholder(strings.TrimSuffix(strings.TrimPrefix(v, lead), lead)) {
			return v
		}
		return lead + tokenPlaceholder + lead
	case isPlaceholder(v):
		return v
	default:
		return tokenPlaceholder
	}
}

func isPlaceholder(v string) bool {
	return strings.HasPrefix(v, "<") && strings.HasSuffix(v, "已删除>")
}

// replaceAccountIDs 把独立的 12 位数字（AWS 账号 ID 的形状）换成占位。与字母、下划线或连字符相连的
// 数字不算，例如 UUID 的最后一段与 13 位的毫秒时间戳。
func replaceAccountIDs(s string) string {
	locs := digitsRe.FindAllStringIndex(s, -1)
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if end-start != 12 || (start > 0 && isIDNeighbor(s[start-1])) || (end < len(s) && isIDNeighbor(s[end])) {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(accountPlaceholder)
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isIDNeighbor(c byte) bool { return isASCIILetter(c) || c == '_' || c == '-' }

// ---- 图片与 base64 数据 ----

// dataURLRe 匹配 data:image/...;base64, URL，第 1 组是保留的前缀。数据部分允许 JSON 转义的 \/。
var dataURLRe = regexp.MustCompile(`(?i)\b(data:image/[a-z0-9.+-]+(?:;[a-z0-9=._-]+)*;base64,)[A-Za-z0-9+/=\\]+`)

// imageBase64Re 匹配 PNG、JPEG、GIF 与 WebP 文件头开头的 base64 数据（ACP image 内容块的 data），
// 很小的图片也能识别。
var imageBase64Re = regexp.MustCompile(`(?:iVBORw0KGgo|/9j/|R0lGOD[dl]h|UklGR)[A-Za-z0-9+/]{8,}={0,2}`)

// longBase64Re 匹配其余不少于 200 个字符的 base64 数据。
var longBase64Re = regexp.MustCompile(`[A-Za-z0-9+/]{200,}={0,2}`)

// ---- 单行化与截断 ----

// ansiRe 匹配终端转义序列：CSI（颜色、光标）、OSC（标题、超链接）与其他两字符序列。
var ansiRe = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[@-Z\\-_])`)

func isLineControl(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }

// flattenControls 把控制字符（含 \r、\n、\t）与 Unicode 行、段分隔符换成空格，保证结果是单行。
func flattenControls(s string) string {
	if !strings.ContainsFunc(s, isLineControl) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isLineControl(r) {
			return ' '
		}
		return r
	}, s)
}

// truncateRunes 在 s 超过 max 个 rune 时截断，并以截断标记结尾，结果不超过 max 个 rune。
// 截断点总在 rune 边界上。
func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	marker := truncMarker
	keep := max - utf8.RuneCountInString(marker)
	if keep < 0 {
		marker, keep = "", max
	}
	n := 0
	for i := range s {
		if n == keep {
			return s[:i] + marker
		}
		n++
	}
	return s
}
