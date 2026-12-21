package main

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	cgRoot   = "/sys/fs/cgroup"
	firstUID = 20000
)

var cgCtrls = []string{"memory", "cpu", "cpuacct", "freezer"}

var names = []string{"popcorn", "remote", "cushion", "rerun", "pilot", "finale", "static", "antenna", "channel", "sitcom", "binge", "recliner", "snack", "subtitle", "spoiler", "credits"}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)

// Sandbox is persisted to <home>/boxes/<id>.json so stopped boxes survive reboots.
type Sandbox struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	UID      int       `json:"uid"`
	MemMB    int       `json:"mem_mb"`
	DiskMB   int       `json:"disk_mb"`
	Created  time.Time `json:"created"`
	State    string    `json:"state"` // running | stopped
	Paused   bool      `json:"paused"`
	ReadyMs  int64     `json:"ready_ms"`
	From     string    `json:"from,omitempty"` // snapshot or box it was made from
	StoppedB int64     `json:"stopped_bytes,omitempty"`

	op sync.Mutex // serialises stop/resume/fork/snapshot/delete

	mu       sync.Mutex
	lastCmd  string
	running  int
	execs    int
	logs     []string
	lastCPU  uint64
	lastAt   time.Time
	cpuPct   float64
	lastExit int
}

var (
	mu    sync.Mutex
	boxes = map[string]*Sandbox{}
)

func (b *Sandbox) rt() string { return filepath.Join(runDir, "sb", b.ID) } // runtime dir (RAM)
func (b *Sandbox) rw() string { return filepath.Join(b.rt(), "rw") }       // capped tmpfs: the box's own data
func (b *Sandbox) upper() string { // the directory that holds everything the box changed
	if cfg.Mode == "bind" {
		return filepath.Join(b.rw(), "root")
	}
	return filepath.Join(b.rw(), "upper")
}
func (b *Sandbox) root() string {
	if cfg.Mode == "bind" {
		return filepath.Join(b.rw(), "root")
	}
	return filepath.Join(b.rt(), "root")
}
func (b *Sandbox) stopSnap() string { return filepath.Join(snapDir(), "@"+b.ID) }
func cg(ctrl, id string) string     { return filepath.Join(cgRoot, ctrl, "couch", id) }

func (b *Sandbox) save() {
	j, _ := json.MarshalIndent(b, "", "  ")
	tmp := filepath.Join(boxDir(), b.ID+".json.tmp")
	if os.WriteFile(tmp, j, 0644) == nil {
		os.Rename(tmp, filepath.Join(boxDir(), b.ID+".json"))
	}
}

func newID() string {
	r := make([]byte, 5)
	rand.Read(r)
	return "sb-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(r))[:6]
}

func lookup(id string) *Sandbox {
	mu.Lock()
	defer mu.Unlock()
	if b, ok := boxes[id]; ok {
		return b
	}
	for _, b := range boxes {
		if b.Name == id {
			return b
		}
	}
	return nil
}

func getBox(w http.ResponseWriter, r *http.Request) *Sandbox {
	b := lookup(r.PathValue("id"))
	if b == nil {
		fail(w, 404, "no such sandbox: "+r.PathValue("id"))
	}
	return b
}

func sorted() []*Sandbox {
	mu.Lock()
	out := make([]*Sandbox, 0, len(boxes))
	for _, b := range boxes {
		out = append(out, b)
	}
	mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func runningCount() int {
	n := 0
	for _, b := range sorted() {
		if b.State == "running" {
			n++
		}
	}
	return n
}

func readInt(p string) uint64 {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return v
}

func writeStr(p, v string) error { return os.WriteFile(p, []byte(v), 0644) }

// ---------- isolation modes ----------

// detectMode tries a throwaway overlay mount. TVs whose kernel lacks overlay
// get "bind" mode: the base is bind-mounted read-only and only /etc, /var,
// /workspace, /tmp, /root and /home are writable.
func detectMode() string {
	d, err := os.MkdirTemp(runDir, "probe")
	if err != nil {
		return "bind"
	}
	defer os.RemoveAll(d)
	for _, s := range []string{"l", "u", "w", "m"} {
		os.Mkdir(filepath.Join(d, s), 0755)
	}
	opts := fmt.Sprintf("lowerdir=%s/l,upperdir=%s/u,workdir=%s/w", d, d, d)
	if syscall.Mount("overlay", d+"/m", "overlay", 0, opts) != nil {
		return "bind"
	}
	syscall.Unmount(d+"/m", syscall.MNT_DETACH)
	return "overlay"
}

var roDirs = []string{"bin", "sbin", "lib", "usr"} // bind mode: shared, read-only

func mounted(p string) bool {
	for _, m := range mountsUnder(p) {
		if m == p {
			return true
		}
	}
	return false
}

func mountsUnder(prefix string) []string {
	b, _ := os.ReadFile("/proc/mounts")
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && (f[1] == prefix || strings.HasPrefix(f[1], prefix+"/")) {
			out = append(out, f[1])
		}
	}
	return out
}

func unmountAll(prefix string) {
	ms := mountsUnder(prefix)
	sort.Slice(ms, func(i, j int) bool { return len(ms[i]) > len(ms[j]) })
	for _, m := range ms {
		syscall.Unmount(m, syscall.MNT_DETACH)
	}
}

// prepare makes the RAM disk for a box (empty) so callers can seed it before mount.
func prepare(b *Sandbox) error {
	if b.DiskMB <= 0 {
		b.DiskMB = 64
	}
	os.MkdirAll(b.rw(), 0755)
	if !mounted(b.rw()) {
		if err := syscall.Mount("tmpfs", b.rw(), "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, fmt.Sprintf("size=%dm,mode=755", b.DiskMB)); err != nil {
			return fmt.Errorf("tmpfs: %w", err)
		}
	}
	return os.MkdirAll(b.upper(), 0755)
}

// mountBox finishes a prepared box: root filesystem, /dev, /proc, cgroups.
func mountBox(b *Sandbox) error {
	root := b.root()
	if cfg.Mode == "bind" {
		for _, d := range []string{"etc", "var"} { // small, writable copies
			if _, err := os.Lstat(filepath.Join(root, d)); os.IsNotExist(err) {
				if err := copyTree(filepath.Join(baseDir(), d), filepath.Join(root, d)); err != nil {
					return fmt.Errorf("seed %s: %w", d, err)
				}
			}
		}
		for _, d := range roDirs {
			src, dst := filepath.Join(baseDir(), d), filepath.Join(root, d)
			if fi, err := os.Lstat(src); err != nil || !fi.IsDir() {
				continue
			}
			os.MkdirAll(dst, 0755)
			if !mounted(dst) {
				if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
					return fmt.Errorf("bind %s: %w", d, err)
				}
				syscall.Mount("", dst, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID, "")
			}
		}
		for _, d := range []string{"tmp", "root", "home", "run", "mnt", "opt", "srv", "media"} {
			os.MkdirAll(filepath.Join(root, d), 0755)
		}
	} else {
		os.MkdirAll(b.rw()+"/work", 0755)
		os.MkdirAll(root, 0755)
		if !mounted(root) {
			opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s/work", baseDir(), b.upper(), b.rw())
			if err := syscall.Mount("overlay", root, "overlay", 0, opts); err != nil {
				return fmt.Errorf("overlay: %w", err)
			}
		}
	}
	dev := root + "/dev"
	os.MkdirAll(dev, 0755)
	if !mounted(dev) {
		if err := syscall.Mount("tmpfs", dev, "tmpfs", syscall.MS_NOSUID|syscall.MS_NOEXEC, "size=64k,mode=755"); err != nil {
			return fmt.Errorf("dev: %w", err)
		}
		for _, n := range []struct {
			name         string
			major, minor int
		}{{"null", 1, 3}, {"zero", 1, 5}, {"full", 1, 7}, {"random", 1, 8}, {"urandom", 1, 9}, {"tty", 5, 0}} {
			p := filepath.Join(dev, n.name)
			syscall.Mknod(p, syscall.S_IFCHR|0666, n.major<<8|n.minor)
			os.Chmod(p, 0666)
		}
		os.Symlink("/proc/self/fd", dev+"/fd")
		os.MkdirAll(dev+"/shm", 01777)
		os.Chmod(dev+"/shm", 01777)
	}
	proc := root + "/proc"
	os.MkdirAll(proc, 0555)
	if !mounted(proc) {
		if err := syscall.Mount("proc", proc, "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
			return fmt.Errorf("proc: %w", err)
		}
	}
	ws := root + "/workspace"
	os.MkdirAll(ws, 0755)
	os.Chown(ws, b.UID, b.UID)
	os.MkdirAll(root+"/tmp", 01777)
	os.Chmod(root+"/tmp", 01777)
	if rc, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		os.WriteFile(root+"/etc/resolv.conf", rc, 0644)
	}
	os.WriteFile(root+"/etc/hostname", []byte(b.Name+"\n"), 0644)
	for _, c := range cgCtrls {
		os.MkdirAll(cg(c, b.ID), 0755)
	}
	writeStr(cg("memory", b.ID)+"/memory.limit_in_bytes", strconv.Itoa(b.MemMB<<20))
	writeStr(cg("memory", b.ID)+"/memory.memsw.limit_in_bytes", strconv.Itoa(b.MemMB<<21))
	writeStr(cg("cpu", b.ID)+"/cpu.shares", "512")
	return nil
}

func pids(id string) []int {
	b, _ := os.ReadFile(cg("memory", id) + "/cgroup.procs")
	var out []int
	for _, f := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(f); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func freeze(id string, on bool) error {
	st := "THAWED"
	if on {
		st = "FROZEN"
	}
	return writeStr(cg("freezer", id)+"/freezer.state", st)
}

func killAll(id string) {
	freeze(id, false)
	for i := 0; i < 30; i++ {
		ps := pids(id)
		if len(ps) == 0 {
			return
		}
		for _, p := range ps {
			syscall.Kill(p, syscall.SIGKILL)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// teardown removes a box's runtime (processes, mounts, RAM disk, cgroups) but not its record.
func teardown(b *Sandbox) {
	killAll(b.ID)
	unmountAll(b.rt())
	for _, c := range cgCtrls {
		os.Remove(cg(c, b.ID))
	}
	if len(mountsUnder(b.rt())) == 0 {
		os.RemoveAll(b.rt())
	}
}

// start builds a runtime for b, optionally seeding its data from a directory.
func start(b *Sandbox, seed string, seedUID int) error {
	if seed != "" {
		if sz := dirSize(seed); sz+(8<<20) > int64(b.DiskMB)<<20 {
			b.DiskMB = int(min(128, (sz>>20)+24))
		}
	}
	if err := prepare(b); err != nil {
		return err
	}
	if seed != "" {
		if err := copyTreeOpts(seed, b.upper(), skipFor(seed), seedUID, b.UID); err != nil {
			return fmt.Errorf("restore: %w", err)
		}
	}
	if err := mountBox(b); err != nil {
		return err
	}
	b.State = "running"
	if b.Paused {
		freeze(b.ID, true)
	}
	return nil
}

func recoverBoxes() {
	ents, _ := os.ReadDir(boxDir())
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		j, err := os.ReadFile(filepath.Join(boxDir(), e.Name()))
		b := &Sandbox{}
		if err != nil || json.Unmarshal(j, b) != nil || b.ID == "" {
			continue
		}
		if b.State == "running" {
			if mounted(b.rw()) { // couchd restarted, the TV did not: carry on
				if err := mountBox(b); err != nil {
					log.Printf("recover %s: %v", b.ID, err)
				}
			} else if _, err := os.Stat(b.stopSnap()); err == nil {
				b.State, b.Paused = "stopped", false // TV rebooted: back to its last stop
				b.save()
				log.Printf("%s (%s) was running when the TV turned off; restored to its last stop", b.ID, b.Name)
			} else {
				os.Remove(filepath.Join(boxDir(), e.Name()))
				log.Printf("%s (%s) was running when the TV turned off and was never stopped; gone", b.ID, b.Name)
				continue
			}
		}
		boxes[b.ID] = b
	}
	log.Printf("recovered %d sandboxes", len(boxes))
}

// ---------- handlers ----------

type createReq struct {
	Name   string `json:"name"`
	MemMB  int    `json:"mem_mb"`
	DiskMB int    `json:"disk_mb"`
	From   string `json:"from"` // snapshot name
}

// newBox allocates a record (uid, name, id) and registers it.
func newBox(req createReq) (*Sandbox, error) {
	if req.MemMB <= 0 {
		req.MemMB = 128
	}
	req.MemMB = min(req.MemMB, 384)
	if req.DiskMB <= 0 {
		req.DiskMB = 64
	}
	req.DiskMB = min(req.DiskMB, 128)
	mu.Lock()
	defer mu.Unlock()
	running, used, usedName := 0, map[int]bool{}, map[string]bool{}
	for _, b := range boxes {
		used[b.UID], usedName[b.Name] = true, true
		if b.State == "running" {
			running++
		}
	}
	if running >= cfg.MaxRunning {
		return nil, fmt.Errorf("region %s is full (%d running sandboxes). it's a tv", cfg.Region, cfg.MaxRunning)
	}
	name := req.Name
	if name == "" {
		for _, n := range names {
			if !usedName[n] {
				name = n
				break
			}
		}
	}
	if name == "" {
		name = fmt.Sprintf("box%d", len(boxes))
	}
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("bad name %q: use a-z, 0-9, . _ -", name)
	}
	if usedName[name] {
		return nil, fmt.Errorf("name taken: %s", name)
	}
	uid := firstUID
	for used[uid] {
		uid++
	}
	b := &Sandbox{ID: newID(), Name: name, UID: uid, MemMB: req.MemMB, DiskMB: req.DiskMB, Created: time.Now(), State: "starting", From: req.From}
	boxes[b.ID] = b
	return b, nil
}

func forget(b *Sandbox) {
	mu.Lock()
	delete(boxes, b.ID)
	mu.Unlock()
	os.Remove(filepath.Join(boxDir(), b.ID+".json"))
}

func createH(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	var req createReq
	readJSON(r, &req)
	seed := ""
	if req.From != "" {
		if src := lookup(req.From); src != nil { // --from a box means fork
			forkWith(w, src, req, t0)
			return
		}
		s, err := findSnap(req.From)
		if err != nil {
			fail(w, 404, err.Error())
			return
		}
		seed = filepath.Join(s, "fs")
	}
	b, err := newBox(req)
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	seedUID := -1
	if seed != "" {
		seedUID = snapUID(filepath.Dir(seed))
	}
	if err := start(b, seed, seedUID); err != nil {
		teardown(b)
		forget(b)
		fail(w, 500, err.Error())
		return
	}
	b.ReadyMs = time.Since(t0).Milliseconds()
	b.save()
	msg := fmt.Sprintf("up in %dms", b.ReadyMs)
	if req.From != "" {
		msg = fmt.Sprintf("restored from snapshot %s in %dms", req.From, b.ReadyMs)
	}
	b.addLog("sys", msg)
	log.Printf("created %s (%s) %s", b.ID, b.Name, msg)
	writeJSON(w, 201, view(b))
}

func forkH(w http.ResponseWriter, r *http.Request) {
	src := getBox(w, r)
	if src == nil {
		return
	}
	var req createReq
	readJSON(r, &req)
	forkWith(w, src, req, time.Now())
}

// forkWith copies a box's files into a new box. Running processes are not copied.
func forkWith(w http.ResponseWriter, src *Sandbox, req createReq, t0 time.Time) {
	src.op.Lock()
	defer src.op.Unlock()
	if req.MemMB == 0 {
		req.MemMB = src.MemMB
	}
	if req.DiskMB == 0 {
		req.DiskMB = src.DiskMB
	}
	req.From = src.Name
	if req.Name == "" {
		req.Name = forkName(src.Name)
	}
	b, err := newBox(req)
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	var seed string
	if src.State == "running" {
		freeze(src.ID, true) // consistent copy: hold the source still
		defer func() {
			if !src.Paused {
				freeze(src.ID, false)
			}
		}()
		seed = src.upper()
	} else {
		seed = filepath.Join(src.stopSnap(), "fs")
	}
	if err := start(b, seed, src.UID); err != nil {
		teardown(b)
		forget(b)
		fail(w, 500, err.Error())
		return
	}
	b.ReadyMs = time.Since(t0).Milliseconds()
	b.save()
	b.addLog("sys", fmt.Sprintf("forked from %s in %dms", src.Name, b.ReadyMs))
	src.addLog("sys", "forked into "+b.Name)
	log.Printf("forked %s -> %s (%s) in %dms", src.Name, b.ID, b.Name, b.ReadyMs)
	writeJSON(w, 201, view(b))
}

func forkName(base string) string {
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s-%d", base, i)
		if lookup(n) == nil {
			return n
		}
	}
}

func deleteH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	b.op.Lock()
	defer b.op.Unlock()
	teardown(b)
	os.RemoveAll(b.stopSnap())
	forget(b)
	pushFeed(b.Name, "sys", "deleted")
	log.Printf("deleted %s (%s)", b.ID, b.Name)
	writeJSON(w, 200, map[string]string{"deleted": b.ID, "name": b.Name})
}

func freezeH(w http.ResponseWriter, r *http.Request, on bool) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	if b.State != "running" {
		fail(w, 409, b.Name+" is "+b.State)
		return
	}
	if err := freeze(b.ID, on); err != nil {
		fail(w, 500, err.Error())
		return
	}
	b.Paused = on
	b.save()
	pushFeed(b.Name, "sys", map[bool]string{true: "paused", false: "unpaused"}[on])
	writeJSON(w, 200, view(b))
}

// stop saves the box's files to the TV's storage and frees its RAM.
func stopH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	b.op.Lock()
	defer b.op.Unlock()
	if b.State != "running" {
		fail(w, 409, b.Name+" is already "+b.State)
		return
	}
	t0 := time.Now()
	freeze(b.ID, true)
	size, err := saveSnap(b.upper(), b.stopSnap(), snapMeta{Name: "@" + b.ID, Box: b.Name, UID: b.UID})
	if err != nil {
		if !b.Paused {
			freeze(b.ID, false)
		}
		fail(w, 507, err.Error())
		return
	}
	teardown(b)
	b.State, b.Paused, b.StoppedB = "stopped", false, size
	b.save()
	msg := fmt.Sprintf("stopped, saved %s in %dms", human(size), time.Since(t0).Milliseconds())
	b.addLog("sys", msg)
	log.Printf("%s (%s) %s", b.ID, b.Name, msg)
	writeJSON(w, 200, view(b))
}

func resumeH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	b.op.Lock()
	defer b.op.Unlock()
	if b.State != "stopped" {
		fail(w, 409, b.Name+" is "+b.State)
		return
	}
	if runningCount() >= cfg.MaxRunning {
		fail(w, 409, fmt.Sprintf("region %s is full (%d running sandboxes)", cfg.Region, cfg.MaxRunning))
		return
	}
	t0 := time.Now()
	if err := start(b, filepath.Join(b.stopSnap(), "fs"), -1); err != nil {
		teardown(b)
		b.State = "stopped"
		fail(w, 500, err.Error())
		return
	}
	b.save()
	msg := fmt.Sprintf("resumed in %dms", time.Since(t0).Milliseconds())
	b.addLog("sys", msg)
	log.Printf("%s (%s) %s", b.ID, b.Name, msg)
	writeJSON(w, 200, view(b))
}
