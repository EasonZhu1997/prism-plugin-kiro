package fakeacp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 记录的种类（Record.Kind）。方向以 Fake 为准：in 是客户端发给 Fake 的，out 是 Fake 发给客户端的。
const (
	KindStart       = "start"            // 进程启动，Args 为命令行参数
	KindRequest     = "request"          // 收到客户端的请求
	KindResponse    = "response"         // 回复客户端的请求（Result 或 Error）
	KindNotifyIn    = "notification-in"  // 收到客户端的通知（例如 session/cancel）
	KindNotifyOut   = "notification-out" // 发给客户端的通知（session/update 等）
	KindRequestOut  = "request-out"      // 发给客户端的请求（session/request_permission 等）
	KindReplyIn     = "reply-in"         // 客户端对 Fake 请求的回复
	KindOpen        = "session-open"     // 会话在该进程中打开（session/new 或 session/load 成功）
	KindClose       = "session-close"    // 会话在该进程中关闭（session/close、session/delete 或进程退出）
	KindBadLine     = "bad-line"         // 收到无法解析的行（Note 为长度，不含原文）
	KindWriteRaw    = "raw-line-out"     // 写出的原样行（无法解析的行或超长行）
	KindStderr      = "stderr"           // 写到 stderr 的行
	KindExit        = "exit"             // 进程退出，ExitCode 为退出码
	maxRecordedBody = 1 << 20            // 发出的消息超过该字节数时记录中省略正文
)

// Record 是一条记录。Params、Result 与 Error 是原始 JSON。
type Record struct {
	Seq        int64           `json:"seq"`
	Time       time.Time       `json:"time"`
	Proc       string          `json:"proc"`
	Kind       string          `json:"kind"`
	Method     string          `json:"method,omitempty"`
	ID         json.RawMessage `json:"id,omitempty"`
	SessionID  string          `json:"sessionId,omitempty"`
	Advertised *bool           `json:"advertised,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      json.RawMessage `json:"error,omitempty"`
	Args       []string        `json:"args,omitempty"`
	ExitCode   *int            `json:"exitCode,omitempty"`
	Note       string          `json:"note,omitempty"`
}

// UpdateKind 返回 session/update 通知的类型：sessionUpdate，session_info_update 时附加 `/<kind>`。
func (r Record) UpdateKind() string {
	if r.Method != "session/update" {
		return ""
	}
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Meta          struct {
				Kiro struct {
					Kind string `json:"kind"`
				} `json:"kiro"`
			} `json:"_meta"`
		} `json:"update"`
	}
	if json.Unmarshal(r.Params, &p) != nil {
		return ""
	}
	k := p.Update.SessionUpdate
	if p.Update.Meta.Kiro.Kind != "" {
		k += "/" + p.Update.Meta.Kiro.Kind
	}
	return k
}

// recorder 收集记录：进程内保留在内存中，设置了目录时另外按进程写 JSONL 文件。
type recorder struct {
	mu      sync.Mutex
	seq     int64
	recs    []Record
	keep    bool
	dir     string
	files   map[string]*os.File
	changed chan struct{}
}

func newRecorder(dir string, keep bool) (*recorder, error) {
	r := &recorder{keep: keep, dir: dir, files: map[string]*os.File{}, changed: make(chan struct{})}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建记录目录失败：%w", err)
		}
	}
	return r, nil
}

func (r *recorder) add(rec Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	rec.Seq = r.seq
	if rec.Time.IsZero() {
		rec.Time = time.Now()
	}
	if r.keep {
		r.recs = append(r.recs, rec)
	}
	if r.dir != "" {
		f := r.files[rec.Proc]
		if f == nil {
			name := fmt.Sprintf("fake-%s-%d.jsonl", rec.Proc, time.Now().UnixNano())
			var err error
			f, err = os.OpenFile(filepath.Join(r.dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				r.files[rec.Proc] = f
			}
		}
		if f != nil {
			if line, err := json.Marshal(rec); err == nil {
				_, _ = f.Write(append(line, '\n'))
			}
		}
	}
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *recorder) snapshot() *Log {
	l, _ := r.snapshotWithSignal()
	return l
}

func (r *recorder) snapshotWithSignal() (*Log, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &Log{Records: append([]Record(nil), r.recs...)}, r.changed
}

func (r *recorder) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.files {
		_ = f.Close()
	}
	r.files = map[string]*os.File{}
}

// ReadLogDir 读取可执行入口写在 dir 中的全部记录，按时间排序（同一进程内按序号）。
// 目录不存在时返回空记录（没有任何 fake-kiro-cli 进程启动过，可用于断言“未调用 Kiro_CLI”）。
// 进程被强制结束时文件末尾可能有不完整的行，读取时忽略。
func ReadLogDir(dir string) (*Log, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return &Log{}, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Record
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		recs, err := parseRecords(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%s：%w", e.Name(), err)
		}
		all = append(all, recs...)
	}
	// 同一进程内时间随序号单调不减，因此按时间、进程名、序号排序与各进程内的顺序一致。
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		if a.Proc != b.Proc {
			return a.Proc < b.Proc
		}
		return a.Seq < b.Seq
	})
	return &Log{Records: all}, nil
}

func parseRecords(r io.Reader) ([]Record, error) {
	br := bufio.NewReader(r)
	var recs []Record
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var rec Record
			if jerr := json.Unmarshal(line, &rec); jerr != nil {
				if errors.Is(err, io.EOF) {
					break // 不完整的末行
				}
				return nil, jerr
			}
			recs = append(recs, rec)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return recs, nil
}

// Log 是一组记录及查询方法。记录按发生顺序排列。
type Log struct {
	Records []Record
}

func (l *Log) filter(keep func(Record) bool) []Record {
	var out []Record
	for _, r := range l.Records {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// Requests 返回收到的全部请求。
func (l *Log) Requests() []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindRequest })
}

// Methods 返回收到的请求的方法名序列。
func (l *Log) Methods() []string {
	var out []string
	for _, r := range l.Requests() {
		out = append(out, r.Method)
	}
	return out
}

// Calls 返回收到的某方法的请求。
func (l *Log) Calls(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindRequest && r.Method == method })
}

// Count 返回收到的某方法请求的次数。
func (l *Log) Count(method string) int { return len(l.Calls(method)) }

// CallsFor 返回某会话上收到的请求（params.sessionId 等于 sessionID）。
func (l *Log) CallsFor(sessionID string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindRequest && r.SessionID == sessionID })
}

// Unadvertised 返回调用了未公布方法的请求（标准方法按能力声明，Kiro 扩展按 Extension_Method_List）。
func (l *Log) Unadvertised() []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindRequest && r.Advertised != nil && !*r.Advertised })
}

// NotificationsIn 返回收到的某方法的通知（method 为空时返回全部）。
func (l *Log) NotificationsIn(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindNotifyIn && (method == "" || r.Method == method) })
}

// NotificationsOut 返回发出的某方法的通知（method 为空时返回全部）。
func (l *Log) NotificationsOut(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindNotifyOut && (method == "" || r.Method == method) })
}

// RequestsOut 返回 Fake 发给客户端的请求（method 为空时返回全部）。
func (l *Log) RequestsOut(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindRequestOut && (method == "" || r.Method == method) })
}

// RepliesIn 返回客户端对 Fake 请求的回复（method 为对应请求的方法，为空时返回全部）。
func (l *Log) RepliesIn(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindReplyIn && (method == "" || r.Method == method) })
}

// PermissionReplies 返回客户端对 session/request_permission 的全部回复。
func (l *Log) PermissionReplies() []Record { return l.RepliesIn("session/request_permission") }

// ResponseTo 返回对请求 req 的响应。
func (l *Log) ResponseTo(req Record) (Record, bool) {
	for _, r := range l.Records {
		if r.Kind == KindResponse && r.Proc == req.Proc && bytes.Equal(r.ID, req.ID) && r.Seq > req.Seq {
			return r, true
		}
	}
	return Record{}, false
}

// Responses 返回发出的某方法请求的响应（method 为空时返回全部）。
func (l *Log) Responses(method string) []Record {
	return l.filter(func(r Record) bool { return r.Kind == KindResponse && (method == "" || r.Method == method) })
}

// Procs 返回出现过的进程名（按首次出现的顺序）。
func (l *Log) Procs() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range l.Records {
		if !seen[r.Proc] {
			seen[r.Proc] = true
			out = append(out, r.Proc)
		}
	}
	return out
}

// ForProc 返回某进程的记录。
func (l *Log) ForProc(proc string) *Log {
	return &Log{Records: l.filter(func(r Record) bool { return r.Proc == proc })}
}

// Starts 返回各进程的启动记录（含命令行参数）。
func (l *Log) Starts() []Record { return l.filter(func(r Record) bool { return r.Kind == KindStart }) }

// Exits 返回各进程的退出记录。
func (l *Log) Exits() []Record { return l.filter(func(r Record) bool { return r.Kind == KindExit }) }

// Span 是会话在某进程中的一次打开及其关闭。
type Span struct {
	Proc      string
	SessionID string
	Open      Record
	// Close 为关闭记录；Closed 为 false 时会话仍然打开。
	Close  Record
	Closed bool
}

// Spans 返回会话的全部打开与关闭配对（sessionID 为空时返回全部会话）。重复打开时，前一次打开视为没有关闭。
func (l *Log) Spans(sessionID string) []Span {
	var spans []Span
	open := map[[2]string]int{} // (proc, session) → spans 下标
	for _, r := range l.Records {
		if sessionID != "" && r.SessionID != sessionID {
			continue
		}
		key := [2]string{r.Proc, r.SessionID}
		switch r.Kind {
		case KindOpen:
			open[key] = len(spans)
			spans = append(spans, Span{Proc: r.Proc, SessionID: r.SessionID, Open: r})
		case KindClose:
			if i, ok := open[key]; ok {
				spans[i].Close, spans[i].Closed = r, true
				delete(open, key)
			}
		}
	}
	return spans
}

// OpenSessions 返回截至记录末尾仍打开着的会话（按 sessionId 排序，去重）。进程退出时会写入关闭记录。
func (l *Log) OpenSessions() []string {
	set := map[string]bool{}
	for _, s := range l.Spans("") {
		if !s.Closed {
			set[s.SessionID] = true
		}
	}
	return sortedKeys(set)
}

// UnpairedOpens 返回没有以 session/close 关闭的打开（进程退出导致的关闭不算配对，删除也不算）。
func (l *Log) UnpairedOpens() []Span {
	var out []Span
	for _, s := range l.Spans("") {
		if !s.Closed || s.Close.Method != "session/close" {
			out = append(out, s)
		}
	}
	return out
}

// Index 返回第一条满足 match 的记录下标，没有时返回 -1。
func (l *Log) Index(match func(Record) bool) int {
	for i, r := range l.Records {
		if match(r) {
			return i
		}
	}
	return -1
}

// UpdateKinds 返回发给某会话的 session/update 的类型序列（sessionID 为空时不限会话）。
func (l *Log) UpdateKinds(sessionID string) []string {
	var out []string
	for _, r := range l.NotificationsOut("session/update") {
		if sessionID != "" && r.SessionID != sessionID {
			continue
		}
		out = append(out, r.UpdateKind())
	}
	return out
}
