// Feature: prism-plugin-kiro, Property 35: 文本外发脱敏
// 覆盖：需求 20.2、20.3、20.4

package redact

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
	"unicode/utf8"
)

// 固定种子：失败时可以原样复现。
const redactPropSeed = 35

const (
	alnumChars  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	upperDigits = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b64Chars    = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/"
	userChars   = "abcdefghijklmnopqrstuvwxyz"
)

// 填充词不含用户名前缀 "zq"、令牌形状与路径，只用来把敏感片段隔开。
var fillerWords = []string{
	"打开", "失败", "error", "retrying", "完成", "connection", "reset", "目录", "读取", "ok",
	"请求超时", "stderr:", "warning", "会话", "加载", "done", "(详见日志)", "第3次",
}

func randString(rng *rand.Rand, alphabet string, minLen, maxLen int) string {
	n := minLen + rng.Intn(maxLen-minLen+1)
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.Intn(len(alphabet))]
	}
	return string(b)
}

// redactCase 是一段含家目录路径、令牌、授权 URL、图片数据与超长行的外发文本。
type redactCase struct {
	Home string   // 用户主目录
	User string   // 家目录中的用户名（随机，且不出现在任何填充词中）
	Text string   // 待脱敏文本
	Leak []string // 脱敏后绝不能再出现的子串
}

// Generate 实现 quick.Generator：每个用例随机混合 1~8 个片段。
func (redactCase) Generate(rng *rand.Rand, _ int) reflect.Value {
	c := redactCase{User: "zq" + randString(rng, userChars, 4, 8)}
	var homeForms []string
	switch rng.Intn(3) {
	case 0:
		c.Home = `C:\Users\` + c.User
		homeForms = []string{
			c.Home + `\proj\main.go`,
			`C:/Users/` + c.User + `/AppData/x.log`,
			`"cwd":"C:\\Users\\` + c.User + `\\proj"`,
			strings.ToLower(c.Home) + `\.kiro`,
		}
	case 1:
		c.Home = `/home/` + c.User
		homeForms = []string{c.Home + `/.kiro/logs/a.log`, `file://` + c.Home + `/x.js:10:5`}
	default:
		c.Home = `/Users/` + c.User
		homeForms = []string{c.Home + `/Library/Logs/kiro.log`, `open ` + c.Home + `/p`}
	}

	var parts []string
	for i, n := 0, 1+rng.Intn(8); i < n; i++ {
		parts = append(parts, fillerWords[rng.Intn(len(fillerWords))])
		switch rng.Intn(9) {
		case 0, 1: // 家目录路径
			parts = append(parts, homeForms[rng.Intn(len(homeForms))])
			c.Leak = append(c.Leak, c.User)
		case 2: // 键值形式的访问令牌
			body := randString(rng, alnumChars, 24, 60)
			keys := []string{"access_token=" + body, `"refresh_token":"` + body + `"`, "Authorization: Bearer " + body, "client_secret=" + body}
			parts = append(parts, keys[rng.Intn(len(keys))])
			c.Leak = append(c.Leak, body)
		case 3: // JWT
			h := randString(rng, alnumChars+"_-", 10, 30)
			p := randString(rng, alnumChars+"_-", 10, 40)
			s := randString(rng, alnumChars+"_-", 10, 40)
			parts = append(parts, "eyJ"+h+"."+p+"."+s)
			c.Leak = append(c.Leak, h, p, s)
		case 4: // AWS 访问密钥 ID
			id := randString(rng, upperDigits, 16, 16)
			parts = append(parts, "AKIA"+id)
			c.Leak = append(c.Leak, id)
		case 5: // OAuth 授权 URL
			id := randString(rng, alnumChars, 16, 32)
			st := randString(rng, alnumChars, 16, 32)
			urls := []string{
				"https://oidc.us-east-1.amazonaws.com/authorize?client_id=" + id + "&state=" + st,
				"https://example.invalid/cb?code=" + id + "&state=" + st,
				"https://view.awsapps.com/start/#/device?user_code=" + id,
			}
			parts = append(parts, urls[rng.Intn(len(urls))])
			c.Leak = append(c.Leak, id)
		case 6: // 图片 base64 数据
			body := randString(rng, b64Chars, 80, 400)
			headers := []string{"iVBORw0KGgo", "/9j/", "R0lGODlh", "UklGR"}
			parts = append(parts, headers[rng.Intn(len(headers))]+body)
			c.Leak = append(c.Leak, body[:40])
		case 7: // data URL 形式的图片
			body := randString(rng, b64Chars, 60, 300)
			parts = append(parts, "data:image/png;base64,"+body)
			c.Leak = append(c.Leak, body[:40])
		default: // 超长行
			parts = append(parts, strings.Repeat(fillerWords[rng.Intn(len(fillerWords))]+" ", 150+rng.Intn(1200)))
		}
	}
	c.Text = strings.Join(parts, " ")
	return reflect.ValueOf(c)
}

func redactPropConfig() *quick.Config {
	return &quick.Config{MaxCount: 300, Rand: rand.New(rand.NewSource(redactPropSeed))}
}

// 对任意外发文本：家目录路径被替换，令牌、授权 URL 与图片数据不再出现，且再次脱敏结果不变。
func TestPropTextRedaction(t *testing.T) {
	prop := func(c redactCase) bool {
		r := New(c.Home)
		out := r.Text(c.Text)
		for _, leak := range c.Leak {
			if strings.Contains(out, leak) {
				t.Logf("脱敏后仍含 %q\n输入：%.300q\n输出：%.300q", leak, c.Text, out)
				return false
			}
		}
		if again := r.Text(out); again != out {
			t.Logf("Text 不幂等：%.200q → %.200q", out, again)
			return false
		}
		return true
	}
	if err := quick.Check(prop, redactPropConfig()); err != nil {
		t.Fatal(err)
	}
}

// 对任意转写的 Kiro stderr 行：同样脱敏，且单行、合法 UTF-8、不超过 2000 个字符。
func TestPropStderrLineRedactionAndLimit(t *testing.T) {
	prop := func(c redactCase) bool {
		r := New(c.Home)
		// 在文本前后加上控制字符与换行，验证单行化。
		line := "\x1b[31m" + c.Text + "\x1b[0m\r\n"
		out := r.StderrLine(line)
		if n := utf8.RuneCountInString(out); n > MaxStderrLineRunes {
			t.Logf("转写行有 %d 个字符，超过 %d", n, MaxStderrLineRunes)
			return false
		}
		if !utf8.ValidString(out) || strings.ContainsAny(out, "\r\n\x1b") {
			t.Logf("转写行不是干净的单行 UTF-8：%.200q", out)
			return false
		}
		for _, leak := range c.Leak {
			if strings.Contains(out, leak) {
				t.Logf("转写行仍含 %q：%.300q", leak, out)
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, redactPropConfig()); err != nil {
		t.Fatal(err)
	}
}
