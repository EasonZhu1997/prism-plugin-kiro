//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// processQueryLimitedInformation 是 OpenProcess 的 PROCESS_QUERY_LIMITED_INFORMATION 权限。
const processQueryLimitedInformation = 0x1000

// prepareCommand 在 Windows 上不做额外设置；强制结束时用 taskkill /T 连同子孙进程一起结束。
func prepareCommand(cmd *exec.Cmd) {}

// killTree 结束 kiro-cli 及其子孙进程（kiro-cli 在 Windows 上还会启动 chat-cli 与 Agent 引擎进程）。
func killTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	killPIDTree(uint32(cmd.Process.Pid))
	_ = cmd.Process.Kill()
}

// killPIDTree 用 taskkill /T /F 结束一个进程及其子孙进程，最多等待 15 秒。
func killPIDTree(pid uint32) {
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.FormatUint(uint64(pid), 10))
	done := make(chan struct{})
	go func() {
		_ = kill.Run()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

// longPath 把 8.3 短路径展开为长路径，供脱敏匹配使用；失败时原样返回。
func longPath(p string) string {
	ptr, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, 1024)
	n, err := syscall.GetLongPathName(ptr, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return p
	}
	return syscall.UTF16ToString(buf[:n])
}

// processTable 用 Toolhelp 快照列出本机全部进程（PID、父 PID 与可执行文件名）。
func processTable() ([]procEntry, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(snap)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	if err := syscall.Process32First(snap, &e); err != nil {
		return nil, err
	}
	var out []procEntry
	for {
		out = append(out, procEntry{PID: e.ProcessID, PPID: e.ParentProcessID, Exe: syscall.UTF16ToString(e.ExeFile[:])})
		if err := syscall.Process32Next(snap, &e); err != nil {
			break
		}
	}
	return out, nil
}

// creationTime 返回进程的创建时间（FILETIME 换算的纳秒数），用于排除 PID 复用；取不到时返回 0。
func creationTime(pid uint32) int64 {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, pid)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0
	}
	return created.Nanoseconds()
}

// descendants 返回 root 及其全部子孙进程，并记下各自的创建时间。
func descendants(root uint32) []procEntry {
	table, err := processTable()
	if err != nil {
		return nil
	}
	children := map[uint32][]procEntry{}
	var rootEntry *procEntry
	for i := range table {
		e := table[i]
		if e.PID == root {
			rootEntry = &table[i]
		}
		children[e.PPID] = append(children[e.PPID], e)
	}
	if rootEntry == nil {
		return nil
	}
	rootTime := creationTime(root)
	out := []procEntry{{PID: rootEntry.PID, PPID: rootEntry.PPID, Exe: rootEntry.Exe, Created: rootTime}}
	queue := []uint32{root}
	seen := map[uint32]bool{root: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if seen[c.PID] {
				continue
			}
			ct := creationTime(c.PID)
			// 子进程不可能早于父进程创建；早于根进程的是 PID 被复用后的无关进程。
			if ct != 0 && rootTime != 0 && ct < rootTime {
				continue
			}
			seen[c.PID] = true
			c.Created = ct
			out = append(out, c)
			queue = append(queue, c.PID)
		}
	}
	return out
}

// aliveOf 返回仍在运行的进程：PID、可执行文件名与创建时间都必须与记录一致。
func aliveOf(entries []procEntry) []procEntry {
	table, err := processTable()
	if err != nil {
		return nil
	}
	running := map[uint32]string{}
	for _, e := range table {
		running[e.PID] = e.Exe
	}
	var out []procEntry
	for _, e := range entries {
		exe, ok := running[e.PID]
		if !ok || exe != e.Exe {
			continue
		}
		if e.Created != 0 && creationTime(e.PID) != e.Created {
			continue
		}
		out = append(out, e)
	}
	return out
}

// killPID 结束单个进程（只用于确认属于探针的残留进程）。
func killPID(pid uint32) { killPIDTree(pid) }
