package bridgeserver

// 本文件实现 PluginBridge v4 的线边界：解码 Hub 的请求，编码响应与事件，以及 snake_case 键名转换。
// SDK 的 marshalWire、unmarshalWire 与 toSnakeWire 是包私有函数，这里按 SDK wire_case.go 的规则重写；
// wire_golden_test.go 以桩适配器驱动 SDK 导出的 StdioServer，逐字节比较两者对同一载荷的输出。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"
)

// 事件信封的 event 字段取值。
const (
	EventPluginEvent   = "plugin.event"
	EventHistoryStream = "history.stream"
)

// 错误信封的 error.code 取值。
const (
	// CodeAdapterError 是没有携带错误码的错误所用的默认值，与 SDK 一致。
	CodeAdapterError = "adapter_error"
	// CodeEncodeError 表示成功响应的载荷无法编码，与 SDK 一致。
	CodeEncodeError = "encode_error"
	// CodeSessionInUse 表示会话正由其他 Kiro 客户端打开，prompt 被拒（设计 D1）。
	CodeSessionInUse = "session_in_use"
	// CodeSessionBusy 表示会话正在执行任务，无法受理新消息或删除（设计 D10）。
	CodeSessionBusy = "session_busy"
)

// Request 是 Hub 写入插件 stdin 的一行请求 {"id","method","params"}。
// Params 保留原始 JSON，由 DecodeParams 解码为具体的参数类型。
type Request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// responseEnvelope 是响应信封 {"id","ok","payload","error"}，字段顺序与标签同 SDK 的 rpcResponse。
type responseEnvelope struct {
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   *errorObject    `json:"error,omitempty"`
}

// errorObject 是响应信封中的错误对象，同 SDK 的 rpcError：空字段不写出。
type errorObject struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// eventEnvelope 是事件信封 {"event","payload"}，同 SDK 的 rpcEvent。
type eventEnvelope struct {
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// DecodeRequest 解析 Hub 发来的一行请求。该行不是合法的请求信封（例如不是 JSON 对象，或 id 不是字符串）
// 时返回错误；SDK 对这样的行不写任何输出，直接读取下一行。
func DecodeRequest(line []byte) (Request, error) {
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		return Request{}, err
	}
	return req, nil
}

// DecodeParams 按 PluginBridge v4 规则把请求的 params 解码到 out（指向参数类型的指针）。
// 与 SDK 的 decodeParams 一致：params 缺省或为 null 时按空对象处理，其余规则见 UnmarshalWire。
func DecodeParams(params json.RawMessage, out any) error {
	data := bytes.TrimSpace(params)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		data = []byte("{}")
	}
	return UnmarshalWire(data, out)
}

// EncodeResponse 编码一行成功响应（以换行结尾），payload 按 MarshalWire 编码。
// payload 无法编码时返回错误。SDK 此时改写为 error.code 为 encode_error、error.message 为该错误文本的
// 失败响应，调用方用 EncodeErrorResponse(id, NewError(CodeEncodeError, err.Error())) 即可得到同样的行。
func EncodeResponse(id string, payload any) ([]byte, error) {
	raw, err := MarshalWire(payload)
	if err != nil {
		return nil, err
	}
	return encodeLine(responseEnvelope{ID: id, OK: true, Payload: raw})
}

// EncodeErrorResponse 编码一行失败响应（以换行结尾）：error.code 取 CodeOf(err)，error.message 取
// err.Error()。与 SDK 一致，空的 message 不写出。
func EncodeErrorResponse(id string, err error) []byte {
	var message string
	if err != nil {
		message = err.Error()
	}
	// 信封只含字符串与布尔值，编码不会失败。
	line, _ := encodeLine(responseEnvelope{ID: id, Error: &errorObject{Code: CodeOf(err), Message: message}})
	return line
}

// EncodePluginEvent 编码一行 plugin.event 事件（以换行结尾）。与 SDK 一致：载荷为
// {"event": 事件, "subscription_id": 订阅 ID}，事件的 CreatedAt 为零值时填入当前 UTC 时间。
// 事件无法编码时返回错误。SDK 遇到这种情况会写出不带 payload 的事件行，Hub 解析时同样会丢弃它，
// 因此调用方应丢弃该事件，不写出。
func EncodePluginEvent(subscriptionID string, event pluginbridge.PluginEvent) ([]byte, error) {
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	raw, err := MarshalWire(map[string]any{
		"subscription_id": subscriptionID,
		"event":           event,
	})
	if err != nil {
		return nil, err
	}
	return encodeLine(eventEnvelope{Event: EventPluginEvent, Payload: raw})
}

// EncodeHistoryStreamEvent 编码一行 history.stream 事件（以换行结尾）。与 SDK 一致：事件的 StreamID
// 改写为 streamID（readHistoryStream 请求中的流 ID），载荷即事件本身。无法编码时的处理同 EncodePluginEvent。
func EncodeHistoryStreamEvent(streamID string, event pluginbridge.HistoryStreamEvent) ([]byte, error) {
	event.StreamID = streamID
	raw, err := MarshalWire(event)
	if err != nil {
		return nil, err
	}
	return encodeLine(eventEnvelope{Event: EventHistoryStream, Payload: raw})
}

// encodeLine 编码信封并追加换行。json.Marshal 与 SDK 所用 json.Encoder 的默认设置相同（转义 HTML 字符），
// Encoder 只是在末尾多写一个换行，因此两者输出逐字节一致。
func encodeLine(envelope any) ([]byte, error) {
	data, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// codedError 是携带 PluginBridge 错误码的错误。
type codedError struct {
	code    string
	message string
}

func (e *codedError) Error() string { return e.message }

// NewError 返回带错误码的错误，例如 NewError(CodeSessionBusy, "会话正在执行任务……")。
// 经 fmt.Errorf 的 %w 包装后错误码仍然有效，error.message 取包装后的完整文本。
func NewError(code, message string) error {
	return &codedError{code: code, message: message}
}

// CodeOf 返回 err 写入错误信封时使用的 error.code：err 链上第一个由 NewError 创建的错误的错误码；
// 没有这样的错误或其错误码为空时返回 CodeAdapterError，与 SDK 一致。
func CodeOf(err error) string {
	var coded *codedError
	if errors.As(err, &coded) {
		if code := strings.TrimSpace(coded.code); code != "" {
			return code
		}
	}
	return CodeAdapterError
}

// MarshalWire 把 Go 值编码为 PluginBridge v4 的线上 JSON，与 SDK 的 marshalWire 逐字节一致：先按 json 标签
// 编码，再解码为通用值，把每一层对象的键（包括 map 与 any 中的动态键）转换为 snake_case 后重新编码。
// 重新编码带来与 SDK 相同的效果：对象的键按字节序排列；数字经 float64 表示，绝对值超过 2^53 的整数会丢失
// 精度；<、>、& 与 U+2028、U+2029 被转义；无效的 UTF-8 先被替换为 U+FFFD，再以该字符本身写出。
func MarshalWire(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, err
	}
	return json.Marshal(toSnakeWire(decoded))
}

// UnmarshalWire 把 PluginBridge v4 的线上 JSON 解码到 out，与 SDK 的 unmarshalWire 一致：任一层出现不是
// snake_case 的键时返回错误；只有 out 类型中结构体字段对应的键被映射回 json 标签名，map 与 any 中的
// 动态值保留 snake_case 键。
func UnmarshalWire(data []byte, out any) error {
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if err := validateSnakeWire(decoded); err != nil {
		return err
	}
	canonical, err := json.Marshal(toPascalWireForType(decoded, reflect.TypeOf(out)))
	if err != nil {
		return err
	}
	return json.Unmarshal(canonical, out)
}

// validateSnakeWire 检查每一层对象的键都已是 snake_case。按键排序检查，使报告的键与 map 遍历顺序无关。
func validateSnakeWire(value any) error {
	switch typed := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			if key != snakeWireKey(key) {
				return fmt.Errorf("PluginBridge v4 要求线上字段使用 snake_case，收到 %q", key)
			}
			if err := validateSnakeWire(typed[key]); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range typed {
			if err := validateSnakeWire(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// toSnakeWire 把通用 JSON 值中每一层对象的键转换为 snake_case。输入只来自 json.Unmarshal 到 any 的结果，
// 因此只需处理对象与数组；SDK 中处理结构体等 Go 值的分支在 marshalWire 里不会走到。
func toSnakeWire(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[snakeWireKey(key)] = toSnakeWire(item)
		}
		if len(out) < len(typed) {
			// 不同的键转换后同名时，SDK 的结果取决于 map 的遍历顺序。这里按原键排序后依次写入，结果确定且
			// 仍是 SDK 可能产生的结果之一；对 ASCII 键，已是 snake_case 的那个键排在最后，取它的值。
			for _, key := range slices.Sorted(maps.Keys(typed)) {
				out[snakeWireKey(key)] = toSnakeWire(typed[key])
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = toSnakeWire(item)
		}
		return out
	default:
		return value
	}
}

// toPascalWireForType 只把 target 类型中结构体字段对应的线上键映射回 json 标签名（没有标签时为字段名），
// map 与 any 中的动态值保留原有的键，与 SDK 一致。
func toPascalWireForType(value any, target reflect.Type) any {
	for target != nil && target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	if target == nil {
		return value
	}
	switch target.Kind() {
	case reflect.Struct:
		typed, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			field, outputKey, found := wireStructField(target, key)
			if !found {
				// json.Unmarshal 会忽略未知字段；保留原键，不改动扩展字段。
				out[key] = item
				continue
			}
			out[outputKey] = toPascalWireForType(item, field.Type)
		}
		return out
	case reflect.Map:
		typed, ok := value.(map[string]any)
		if !ok || target.Key().Kind() != reflect.String {
			return value
		}
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = toPascalWireForType(item, target.Elem())
		}
		return out
	case reflect.Slice, reflect.Array:
		typed, ok := value.([]any)
		if !ok {
			return value
		}
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = toPascalWireForType(item, target.Elem())
		}
		return out
	default:
		return value
	}
}

// wireStructField 在结构体 target 的导出字段中查找线上键 wireKey 对应的字段：wireKey 等于 json 标签名或
// 字段名转换后的 snake_case 时匹配，返回该字段与解码时使用的键。标签为 "-" 的字段不参与匹配。
func wireStructField(target reflect.Type, wireKey string) (reflect.StructField, string, bool) {
	for index := 0; index < target.NumField(); index++ {
		field := target.Field(index)
		if field.PkgPath != "" || field.Tag.Get("json") == "-" {
			continue
		}
		outputKey, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if outputKey == "" {
			outputKey = field.Name
		}
		if wireKey == snakeWireKey(outputKey) || wireKey == snakeWireKey(field.Name) {
			return field, outputKey, true
		}
	}
	return reflect.StructField{}, "", false
}

// snakeWireKey 按 SDK 的规则把键转换为 snake_case：除首字符外，大写字母的前一个字符是小写字母，或后一个
// 字符是小写字母时，在它前面插入下划线；所有字符再转为小写。例如 PluginID → plugin_id、
// MIMEType → mime_type、URLs → ur_ls。大小写判断使用 unicode 包，对非 ASCII 字母同样生效。
func snakeWireKey(key string) string {
	var out strings.Builder
	runes := []rune(key)
	for index, char := range runes {
		if unicode.IsUpper(char) && index > 0 && (unicode.IsLower(runes[index-1]) || (index+1 < len(runes) && unicode.IsLower(runes[index+1]))) {
			out.WriteByte('_')
		}
		out.WriteRune(unicode.ToLower(char))
	}
	return out.String()
}
