package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func execH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	var req struct {
		Cmd     string            `json:"cmd"`
		Cwd     string            `json:"cwd"`
		Timeout int               `json:"timeout_s"`
		Env     map[string]string `json:"env"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Cmd) == "" {
		fail(w, 400, "cmd required")
		return
	}
	if b.State != "running" {
		fail(w, 409, b.Name+" is stopped. run: couch resume "+b.Name)
		return
	}
	if b.Paused {
		fail(w, 409, b.Name+" is paused. run: couch unpause "+b.Name)
		return
	}
	if req.Cwd == "" {
		req.Cwd = "/workspace"
	}
	if req.Timeout <= 0 || req.Timeout > 1800 {
		req.Timeout = 300
	}
	env := []string{"PATH=/usr/bin:/bin"}
	for k, v := range req.Env {
		env = append(env, "COUCH_E_"+k+"="+v)
	}
	cmd := exec.Command(self, "__enter", b.ID, strconv.Itoa(b.UID), b.root(), req.Cwd, req.Cmd)
	cmd.Env = env
	streamProc(w, r, b, cmd, strings.Join(strings.Fields(strings.ReplaceAll(req.Cmd, "\n", " ; ")), " "), req.Timeout, func() { killAll(b.ID) })
}

// streamProc runs cmd for a box and streams its output to the client as NDJSON
// ({t:out|err, d} lines, then {t:exit, code, ms}). Whole lines also go to the TV feed.
// kill is called on timeout or when the client goes away.
func streamProc(w http.ResponseWriter, r *http.Request, b *Sandbox, cmd *exec.Cmd, feedLine string, timeoutS int, kill func()) int {
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		fail(w, 500, err.Error())
		return -1
	}
	b.mu.Lock()
	b.lastCmd, b.running, b.execs = feedLine, b.running+1, b.execs+1
	b.mu.Unlock()
	b.addLog("cmd", feedLine)

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	var wmu sync.Mutex
	emit := func(v map[string]any) {
		wmu.Lock()
		defer wmu.Unlock()
		json.NewEncoder(w).Encode(v)
		if fl != nil {
			fl.Flush()
		}
	}
	var wg sync.WaitGroup
	pump := func(rd io.Reader, kind string) {
		defer wg.Done()
		buf := make([]byte, 8192)
		pending := "" // the dashboard feed only gets whole lines
		for {
			n, err := rd.Read(buf)
			if n > 0 {
				s := string(buf[:n])
				emit(map[string]any{"t": kind, "d": s})
				pending += s
				if i := strings.LastIndexByte(pending, '\n'); i >= 0 {
					b.addLog(kind, pending[:i])
					pending = pending[i+1:]
				}
				if len(pending) > 4096 {
					b.addLog(kind, pending)
					pending = ""
				}
			}
			if err != nil {
				if pending != "" {
					b.addLog(kind, pending)
				}
				return
			}
		}
	}
	wg.Add(2)
	go pump(stdout, "out")
	go pump(stderr, "err")
	var timedOut atomic.Bool
	timer := time.AfterFunc(time.Duration(timeoutS)*time.Second, func() { timedOut.Store(true); kill() })
	done := make(chan struct{})
	go func() { // client went away: stop the work
		select {
		case <-r.Context().Done():
			kill()
		case <-done:
		}
	}()
	wg.Wait()
	err := cmd.Wait()
	close(done)
	timer.Stop()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	ms := time.Since(t0).Milliseconds()
	b.mu.Lock()
	b.running--
	b.lastExit = code
	b.mu.Unlock()
	pushFeed(b.Name, "exit", fmt.Sprintf("exit %d · %.1fs", code, float64(ms)/1000))
	ev := map[string]any{"t": "exit", "code": code, "ms": ms}
	if timedOut.Load() {
		ev["timeout"] = true
	}
	emit(ev)
	return code
}

// enter runs as a child of couchd (still root): join cgroups, set limits, chroot, drop to the sandbox uid, exec sh -c.
func enter(a []string) {
	if len(a) < 5 {
		os.Exit(111)
	}
	id, root, cwd, cmdline := a[0], a[2], a[3], a[4]
	uid, _ := strconv.Atoi(a[1])
	pid := strconv.Itoa(os.Getpid())
	for _, c := range cgCtrls {
		if err := writeStr(cg(c, id)+"/cgroup.procs", pid); err != nil {
			fmt.Fprintln(os.Stderr, "couch: cgroup:", err)
			os.Exit(111)
		}
	}
	env := append(baseEnv(id), compatEnv(root)...)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "COUCH_E_") {
			env = append(env, strings.TrimPrefix(kv, "COUCH_E_"))
		}
	}
	if err := jail(root, uid); err != nil {
		fmt.Fprintln(os.Stderr, "couch: jail:", err)
		os.Exit(111)
	}
	if err := syscall.Chdir(cwd); err != nil {
		syscall.Chdir("/workspace")
	}
	err := syscall.Exec("/bin/sh", []string{"sh", "-c", cmdline}, env)
	fmt.Fprintln(os.Stderr, "couch: exec:", err)
	os.Exit(127)
}

func baseEnv(id string) []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/workspace", "USER=sandbox", "TERM=xterm-256color", "LANG=C.UTF-8",
		"PYTHONUNBUFFERED=1", "SANDBOX_ID=" + id, "COUCH_REGION=" + cfg.Region,
	}
}

const rlimitNproc = 6

func jail(root string, uid int) error {
	syscall.Setrlimit(rlimitNproc, &syscall.Rlimit{Cur: 256, Max: 256})
	syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 4096, Max: 4096})
	if err := syscall.Chroot(root); err != nil {
		return err
	}
	if err := syscall.Chdir("/"); err != nil {
		return err
	}
	if err := syscall.Setgroups([]int{}); err != nil {
		return err
	}
	if err := syscall.Setgid(uid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}

// ---------- files (done inside the jail, as the sandbox user, so symlinks can't escape) ----------

func fileHelper(a []string) {
	// __file put|get id uid root path [mode]
	if len(a) < 5 {
		os.Exit(111)
	}
	op, root, path := a[0], a[3], a[4]
	uid, _ := strconv.Atoi(a[2])
	if err := jail(root, uid); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(111)
	}
	if !strings.HasPrefix(path, "/") {
		path = "/workspace/" + path
	}
	switch op {
	case "put":
		mode := os.FileMode(0644)
		if len(a) > 5 && a[5] == "x" {
			mode = 0755
		}
		os.MkdirAll(filepath.Dir(path), 0755)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if _, err := io.Copy(f, os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		f.Close()
	case "get":
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		io.Copy(os.Stdout, f)
	}
}

func putFile(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	if b.State != "running" {
		fail(w, 409, b.Name+" is stopped")
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		fail(w, 400, "path required")
		return
	}
	mode := ""
	if r.URL.Query().Get("exec") == "1" {
		mode = "x"
	}
	cmd := exec.Command(self, "__file", "put", b.ID, strconv.Itoa(b.UID), b.root(), p, mode)
	cmd.Stdin = io.LimitReader(r.Body, 64<<20)
	if out, err := cmd.CombinedOutput(); err != nil {
		fail(w, 400, strings.TrimSpace(string(out)))
		return
	}
	b.addLog("sys", "wrote "+p)
	writeJSON(w, 200, map[string]string{"wrote": p})
}

func getFile(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	if b.State != "running" {
		fail(w, 409, b.Name+" is stopped")
		return
	}
	p := r.URL.Query().Get("path")
	cmd := exec.Command(self, "__file", "get", b.ID, strconv.Itoa(b.UID), b.root(), p)
	out, err := cmd.Output()
	if err != nil {
		fail(w, 404, "cannot read "+p)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(out)
}
