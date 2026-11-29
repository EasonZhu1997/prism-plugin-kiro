package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// exchange 是探针的一次协议交互记录：一次请求及其响应、一次通知、一次对入站请求的回复，
// 或某个进程上不属于任何请求窗口的后台通知。Inbound 保存窗口内到达的通知与入站请求原文，
// 其中下标不小于 TailFrom 的项在响应之后到达。Fixture 非空时，sanitize 把该记录写入同名夹具
// （按场景分组），否则按方法名分组。
type exchange struct {
	Seq        int               `json:"seq"`
	Step       string            `json:"step"`
	Proc       string            `json:"proc"`
	Kind       string            `json:"kind"` // call | notify | reply | background | shutdown
	Fixture    string            `json:"fixture,omitempty"`
	Method     string            `json:"method,omitempty"`
	Advertised *bool             `json:"advertised,omitempty"`
	Params     json.RawMessage   `json:"params,omitempty"`
	Result     json.RawMessage   `json:"result,omitempty"`
	Error      *rpcError         `json:"error,omitempty"`
	Outcome    string            `json:"outcome"` // ok | rpc_error | timeout | exited | write_failed | skipped | info
	StartMs    int64             `json:"startMs"`
	ElapsedMs  int64             `json:"elapsedMs"`
	Inbound    []json.RawMessage `json:"inbound,omitempty"`
	TailFrom   *int              `json:"tailFrom,omitempty"`
	Note       string            `json:"note,omitempty"`
}

// privateMarkers 是脱敏时需要替换或检查的隐私值。它只写入仓库之外的输出目录。
type privateMarkers struct {
	OwnedSessions  map[string]string `json:"ownedSessions"`
	SeenSessionIDs []string          `json:"seenSessionIds"`
	SeenCwds       []string          `json:"seenCwds"`
	SeenTitles     []string          `json:"seenTitles"`
	ProjectDir     string            `json:"projectDir"`
	ProjectDirLong string            `json:"projectDirLong"`
	HomeDir        string            `json:"homeDir"`
	HomeDirLong    string            `json:"homeDirLong"`
	TempDir        string            `json:"tempDir"`
	TempDirLong    string            `json:"tempDirLong"`
	UserName       string            `json:"userName"`
	HostName       string            `json:"hostName"`
}

// recorder 把原始帧、stderr、交互记录与观察结果写入输出目录。
type recorder struct {
	mu        sync.Mutex
	start     time.Time
	dir       string
	framesF   *os.File
	frames    *bufio.Writer
	logF      *os.File
	stderrF   map[string]*os.File
	stderrMem map[string][]string
	exchanges []*exchange
	findings  map[string]any
	seq       int64
}

func newRecorder(dir string) (*recorder, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ff, err := os.OpenFile(filepath.Join(dir, "frames.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(dir, "probe.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = ff.Close()
		return nil, err
	}
	return &recorder{
		start:     time.Now(),
		dir:       dir,
		framesF:   ff,
		frames:    bufio.NewWriterSize(ff, 1<<20),
		logF:      lf,
		stderrF:   map[string]*os.File{},
		stderrMem: map[string][]string{},
		findings:  map[string]any{},
	}, nil
}

func (r *recorder) sinceMs(t time.Time) int64 { return t.Sub(r.start).Milliseconds() }

// frame 把一行原始协议帧写入 frames.jsonl。
func (r *recorder) frame(procName, dir string, line []byte, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	rec := map[string]any{"seq": r.seq, "ms": r.sinceMs(at), "proc": procName, "dir": dir}
	if json.Valid(line) {
		rec["msg"] = json.RawMessage(line)
	} else {
		rec["text"] = string(line)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = r.frames.Write(b)
	_ = r.frames.WriteByte('\n')
	_ = r.frames.Flush()
}

// stderr 记录 kiro-cli 的一行 stderr（只作诊断文本）。
func (r *recorder) stderr(procName, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.stderrF[procName]
	if f == nil {
		var err error
		f, err = os.OpenFile(filepath.Join(r.dir, procName+".stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err == nil {
			r.stderrF[procName] = f
		}
	}
	if f != nil {
		fmt.Fprintf(f, "%8dms %s\n", r.sinceMs(time.Now()), line)
	}
	if mem := r.stderrMem[procName]; len(mem) < 5000 {
		r.stderrMem[procName] = append(mem, line)
	}
}

func (r *recorder) stderrLines(procName string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stderrMem[procName]...)
}

func (r *recorder) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.logF, "%8dms %s\n", r.sinceMs(time.Now()), msg)
}

func (r *recorder) add(ex *exchange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ex.Seq = len(r.exchanges) + 1
	r.exchanges = append(r.exchanges, ex)
}

func (r *recorder) find(key string, v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.findings[key] = v
}

// finding 读取已记录的观察结果，不存在时返回 nil。
func (r *recorder) finding(key string) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.findings[key]
}

func (r *recorder) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.frames.Flush()
	_ = r.framesF.Close()
	_ = r.logF.Close()
	for _, f := range r.stderrF {
		_ = f.Close()
	}
}

// writeOutputs 写出 exchanges.json、findings.json、stderr.json、private.json 与 summary.md。
func (r *recorder) writeOutputs(pm privateMarkers) error {
	r.mu.Lock()
	exchanges := append([]*exchange(nil), r.exchanges...)
	findings := make(map[string]any, len(r.findings))
	for k, v := range r.findings {
		findings[k] = v
	}
	stderr := make(map[string][]string, len(r.stderrMem))
	for k, v := range r.stderrMem {
		stderr[k] = append([]string(nil), v...)
	}
	r.mu.Unlock()

	files := map[string]any{
		"exchanges.json": exchanges,
		"findings.json":  findings,
		"stderr.json":    stderr,
		"private.json":   pm,
	}
	for name, v := range files {
		if err := writeJSONFile(filepath.Join(r.dir, name), v); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(r.dir, "summary.md"), []byte(summaryMarkdown(exchanges)), 0o600)
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// summaryMarkdown 生成一张步骤表，方便人工查看（原始数据，只在输出目录中）。
func summaryMarkdown(exchanges []*exchange) string {
	var b strings.Builder
	b.WriteString("# acpprobe 步骤摘要（原始记录，含隐私数据，不得复制进仓库）\n\n")
	b.WriteString("| # | 步骤 | 方法 | 已公布 | 结果 | 耗时 ms | 错误码 | 错误信息 | 通知数 |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, ex := range exchanges {
		adv := ""
		if ex.Advertised != nil {
			adv = fmt.Sprint(*ex.Advertised)
		}
		code, msg := "", ""
		if ex.Error != nil {
			code = fmt.Sprint(ex.Error.Code)
			msg = ex.Error.Message
		}
		if msg == "" {
			msg = ex.Note
		}
		msg = strings.ReplaceAll(truncate(msg, 160), "|", "\\|")
		msg = strings.ReplaceAll(msg, "\n", " ")
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s | %d | %s | %s | %d |\n",
			ex.Seq, ex.Step, ex.Method, adv, ex.Outcome, ex.ElapsedMs, code, msg, len(ex.Inbound))
	}
	return b.String()
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func mustJSON(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(fmt.Sprintf("%q", "无法编码："+err.Error()))
	}
	return b
}
