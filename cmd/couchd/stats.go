package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- activity feed (for the TV dashboard) ----------

type feedItem struct {
	S int64  `json:"s"`
	B string `json:"b"`
	K string `json:"k"`
	L string `json:"l"`
}

var (
	feedMu  sync.Mutex
	feed    []feedItem
	feedSeq int64
)

func pushFeed(box, kind, l string) {
	feedMu.Lock()
	feedSeq++
	feed = append(feed, feedItem{feedSeq, box, kind, l})
	if len(feed) > 80 {
		feed = feed[len(feed)-80:]
	}
	feedMu.Unlock()
}

func (b *Sandbox) addLog(kind, s string) {
	b.mu.Lock()
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if len(l) > 160 {
			l = l[:160]
		}
		b.logs = append(b.logs, l)
		pushFeed(b.Name, kind, l)
	}
	if n := len(b.logs); n > 40 {
		b.logs = b.logs[n-40:]
	}
	b.mu.Unlock()
}

// ---------- views ----------

type boxView struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"` // running | idle | paused | stopped
	MemMB    int     `json:"mem_mb"`
	DiskMB   int     `json:"disk_mb"`
	MemUsed  uint64  `json:"mem_used"`
	DiskUsed int64   `json:"disk_used"`
	CPU      float64 `json:"cpu_pct"`
	Procs    int     `json:"procs"`
	Created  string  `json:"created"`
	AgeS     int64   `json:"age_s"`
	ReadyMs  int64   `json:"ready_ms"`
	From     string  `json:"from,omitempty"`
	LastCmd  string  `json:"last_cmd"`
	LastExit int     `json:"last_exit"`
	Execs    int     `json:"execs"`
	Saved    int64   `json:"saved_bytes,omitempty"`
}

func view(b *Sandbox) boxView {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := boxView{
		ID: b.ID, Name: b.Name, MemMB: b.MemMB, DiskMB: b.DiskMB,
		Created: b.Created.Format(time.RFC3339), AgeS: int64(time.Since(b.Created).Seconds()),
		ReadyMs: b.ReadyMs, From: b.From, LastCmd: b.lastCmd, LastExit: b.lastExit, Execs: b.execs,
	}
	switch {
	case b.State != "running":
		v.Status, v.Saved = "stopped", b.StoppedB
		return v
	case b.Paused:
		v.Status = "paused"
	case b.running > 0:
		v.Status = "running"
	default:
		v.Status = "idle"
	}
	v.MemUsed = readInt(cg("memory", b.ID) + "/memory.usage_in_bytes")
	v.CPU, v.Procs = b.cpuPct, len(pids(b.ID))
	v.DiskUsed = tmpfsUsed(b.rw())
	return v
}

func tmpfsUsed(p string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(p, &s) != nil {
		return 0
	}
	return int64(s.Blocks-s.Bfree) * int64(s.Bsize)
}

func listH(w http.ResponseWriter, r *http.Request) {
	vs := []boxView{}
	for _, b := range sorted() {
		vs = append(vs, view(b))
	}
	writeJSON(w, 200, vs)
}

func infoH(w http.ResponseWriter, r *http.Request) {
	if b := getBox(w, r); b != nil {
		writeJSON(w, 200, view(b))
	}
}

// ---------- host ----------

type hostInfo struct {
	sync.Mutex
	cpu                 float64
	prevIdle, prevTotal uint64
	model, kernel       string
	cores               int
	memTotal            uint64
}

var host hostInfo

func (h *hostInfo) init() {
	h.cores = runtime.NumCPU()
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		h.kernel = strings.SplitN(strings.TrimSpace(string(b)), "-", 2)[0]
	}
	h.memTotal, _ = meminfo()
	h.model = "LG webOS TV"
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "luna-send", "-n", "1", "-f", "luna://com.webos.service.tv.systemproperty/getSystemInfo", `{"keys":["modelName"]}`).Output()
	if err == nil {
		var r struct {
			ModelName string `json:"modelName"`
		}
		if json.Unmarshal(out, &r) == nil && r.ModelName != "" {
			h.model = "LG " + r.ModelName
		}
	}
}

func sampler() {
	for {
		now := time.Now()
		for _, b := range sorted() {
			if b.State != "running" {
				continue
			}
			u := readInt(cg("cpuacct", b.ID) + "/cpuacct.usage")
			b.mu.Lock()
			if !b.lastAt.IsZero() && u >= b.lastCPU {
				b.cpuPct = float64(u-b.lastCPU) / float64(now.Sub(b.lastAt).Nanoseconds()) / float64(host.cores) * 100
			}
			b.lastCPU, b.lastAt = u, now
			b.mu.Unlock()
		}
		if s, err := os.ReadFile("/proc/stat"); err == nil {
			f := strings.Fields(strings.SplitN(string(s), "\n", 2)[0])
			var total, idle uint64
			for i, x := range f[1:] {
				v, _ := strconv.ParseUint(x, 10, 64)
				total += v
				if i == 3 || i == 4 {
					idle += v
				}
			}
			host.Lock()
			if host.prevTotal > 0 && total > host.prevTotal {
				host.cpu = 100 * (1 - float64(idle-host.prevIdle)/float64(total-host.prevTotal))
			}
			host.prevIdle, host.prevTotal = idle, total
			host.Unlock()
		}
		time.Sleep(time.Second)
	}
}

func meminfo() (total, avail uint64) {
	b, _ := os.ReadFile("/proc/meminfo")
	m := map[string]uint64{}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			v, _ := strconv.ParseUint(f[1], 10, 64)
			m[strings.TrimSuffix(f[0], ":")] = v * 1024
		}
	}
	if a, ok := m["MemAvailable"]; ok {
		return m["MemTotal"], a
	}
	return m["MemTotal"], m["MemFree"] + m["Buffers"] + m["Cached"]
}

func stats(w http.ResponseWriter, r *http.Request) {
	local := strings.HasPrefix(r.RemoteAddr, "127.0.0.1:")
	if !local && strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") != token {
		fail(w, 401, "unauthorized")
		return
	}
	vs := []boxView{}
	for _, b := range sorted() {
		vs = append(vs, view(b))
	}
	var fd []feedItem
	if local {
		feedMu.Lock()
		fd = append(fd, feed...)
		feedMu.Unlock()
	}
	_, avail := meminfo()
	host.Lock()
	cpu := host.cpu
	host.Unlock()
	up, _ := os.ReadFile("/proc/uptime")
	upS, _ := strconv.ParseFloat(strings.Fields(string(up) + " 0")[0], 64)
	writeJSON(w, 200, map[string]any{
		"feed": fd, "region": cfg.Region, "mode": cfg.Mode, "version": version, "now": time.Now().UnixMilli(),
		"host": map[string]any{"cores": host.cores, "cpu_pct": cpu, "mem_total": host.memTotal, "mem_avail": avail,
			"uptime_s": int64(upS), "kernel": host.kernel, "model": host.model, "storage_free": storageFree()},
		"snapshots_bytes": dirSize(snapDir()), "snapshot_cap_bytes": int64(cfg.SnapCapMB) << 20,
		"sandboxes": vs,
	})
}
