package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// A snapshot is a copy of a box's own files (its overlay upper layer, or its
// writable dirs in bind mode) on the TV's storage: <home>/snapshots/<name>/fs.
// Named snapshots are made with `couch snapshot`; "@<id>" ones hold stopped boxes.

type snapMeta struct {
	Name    string    `json:"name"`
	Box     string    `json:"box"`
	Created time.Time `json:"created"`
	Bytes   int64     `json:"bytes"`
	Mode    string    `json:"mode"`
	UID     int       `json:"uid"` // owner of the box's files when saved
}

func findSnap(name string) (string, error) {
	if !nameRe.MatchString(name) {
		return "", fmt.Errorf("no such snapshot or sandbox: %s", name)
	}
	p := filepath.Join(snapDir(), name)
	if _, err := os.Stat(filepath.Join(p, "fs")); err != nil {
		return "", fmt.Errorf("no such snapshot or sandbox: %s", name)
	}
	return p, nil
}

func snapUID(dir string) int {
	var m snapMeta
	if j, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil && json.Unmarshal(j, &m) == nil && m.UID >= firstUID {
		return m.UID
	}
	return -1
}

// skipFor returns which top-level entries of a box's data dir are not the box's own.
func skipFor(src string) func(rel string) bool {
	if cfg.Mode != "bind" {
		return nil
	}
	skip := map[string]bool{"dev": true, "proc": true}
	for _, d := range roDirs {
		skip[d] = true
	}
	return func(rel string) bool { return skip[strings.SplitN(rel, "/", 2)[0]] && !strings.Contains(rel, "/") }
}

func storageFree() int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(cfg.Home, &s) != nil {
		return 0
	}
	return int64(s.Bavail) * int64(s.Bsize)
}

// saveSnap copies src into dst (replacing it) if it fits the caps.
func saveSnap(src, dst string, m snapMeta) (int64, error) {
	skip := skipFor(src)
	size := dirSizeSkip(src, skip)
	others := dirSize(snapDir()) - dirSize(dst)
	if others+size > int64(cfg.SnapCapMB)<<20 {
		return 0, fmt.Errorf("saved state would be %s, over this region's %d MB cap. delete some snapshots (couch snapshots)", human(others+size), cfg.SnapCapMB)
	}
	if storageFree()-size < int64(cfg.MinFreeMB)<<20 {
		return 0, fmt.Errorf("not enough free storage on the tv (%s free, keeping %d MB for webOS)", human(storageFree()), cfg.MinFreeMB)
	}
	tmp := dst + ".tmp"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0755); err != nil {
		return 0, err
	}
	if err := copyTreeSkip(src, filepath.Join(tmp, "fs"), skip); err != nil {
		os.RemoveAll(tmp)
		return 0, err
	}
	m.Created, m.Bytes, m.Mode = time.Now(), size, cfg.Mode
	j, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(filepath.Join(tmp, "meta.json"), j, 0644)
	os.RemoveAll(dst)
	if err := os.Rename(tmp, dst); err != nil {
		return 0, err
	}
	syscall.Sync()
	return size, nil
}

func snapshotH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	readJSON(r, &req)
	if !nameRe.MatchString(req.Name) {
		fail(w, 400, "snapshot name required (a-z, 0-9, . _ -)")
		return
	}
	if lookup(req.Name) != nil {
		fail(w, 409, "a sandbox is already called "+req.Name)
		return
	}
	b.op.Lock()
	defer b.op.Unlock()
	t0 := time.Now()
	src := filepath.Join(b.stopSnap(), "fs")
	if b.State == "running" {
		freeze(b.ID, true)
		defer func() {
			if !b.Paused {
				freeze(b.ID, false)
			}
		}()
		src = b.upper()
	}
	size, err := saveSnap(src, filepath.Join(snapDir(), req.Name), snapMeta{Name: req.Name, Box: b.Name, UID: b.UID})
	if err != nil {
		fail(w, 507, err.Error())
		return
	}
	msg := fmt.Sprintf("snapshot %s saved, %s in %dms", req.Name, human(size), time.Since(t0).Milliseconds())
	b.addLog("sys", msg)
	log.Printf("%s: %s", b.Name, msg)
	writeJSON(w, 201, map[string]any{"name": req.Name, "box": b.Name, "bytes": size})
}

func snapListH(w http.ResponseWriter, r *http.Request) {
	ents, _ := os.ReadDir(snapDir())
	out := []snapMeta{}
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "@") || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		var m snapMeta
		if j, err := os.ReadFile(filepath.Join(snapDir(), e.Name(), "meta.json")); err == nil && json.Unmarshal(j, &m) == nil {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	used := dirSize(snapDir())
	writeJSON(w, 200, map[string]any{"snapshots": out, "used_bytes": used, "cap_bytes": int64(cfg.SnapCapMB) << 20, "storage_free_bytes": storageFree()})
}

func snapDeleteH(w http.ResponseWriter, r *http.Request) {
	p, err := findSnap(r.PathValue("name"))
	if err != nil || strings.HasPrefix(r.PathValue("name"), "@") {
		fail(w, 404, "no such snapshot: "+r.PathValue("name"))
		return
	}
	os.RemoveAll(p)
	writeJSON(w, 200, map[string]string{"deleted": r.PathValue("name")})
}

// ---------- copying with overlay metadata intact ----------

func copyTree(src, dst string) error { return copyTreeOpts(src, dst, nil, -1, -1) }

func copyTreeSkip(src, dst string, skip func(rel string) bool) error {
	return copyTreeOpts(src, dst, skip, -1, -1)
}

// copyTreeSkip copies a directory tree preserving owners, modes, symlinks,
// device nodes (overlay whiteouts are 0:0 char devices) and xattrs (overlay
// opaque-directory markers). It never follows symlinks.
func copyTreeOpts(src, dst string, skip func(rel string) bool, fromUID, toUID int) error {
	owner := func(id uint32) int { // a new box has its own uid: hand the old box's files over
		if fromUID >= 0 && int(id) == fromUID {
			return toUID
		}
		return int(id)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel != "." && skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			return err
		}
		mode := os.FileMode(st.Mode & 07777)
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFDIR:
			if err := os.MkdirAll(target, 0700); err != nil {
				return err
			}
			defer os.Chmod(target, mode) // after children are written
			os.Chmod(target, mode|0700)
		case syscall.S_IFREG:
			if err := copyFile(p, target, mode); err != nil {
				return err
			}
		case syscall.S_IFLNK:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			os.Remove(target)
			if err := os.Symlink(l, target); err != nil {
				return err
			}
			syscall.Lchown(target, owner(st.Uid), owner(st.Gid))
			return nil
		case syscall.S_IFCHR, syscall.S_IFBLK, syscall.S_IFIFO:
			os.Remove(target)
			if err := syscall.Mknod(target, st.Mode, int(st.Rdev)); err != nil {
				return err
			}
		default: // sockets: skip
			return nil
		}
		os.Lchown(target, owner(st.Uid), owner(st.Gid))
		copyXattrs(p, target)
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			os.Chmod(target, mode)
		}
		return nil
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func copyXattrs(src, dst string) {
	buf := make([]byte, 4096)
	n, err := syscall.Listxattr(src, buf)
	if err != nil || n <= 0 {
		return
	}
	for _, name := range strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00") {
		if name == "" || strings.HasPrefix(name, "security.selinux") {
			continue
		}
		v := make([]byte, 4096)
		m, err := syscall.Getxattr(src, name, v)
		if err != nil {
			continue
		}
		syscall.Setxattr(dst, name, v[:m], 0)
	}
}

func dirSize(p string) int64 { return dirSizeSkip(p, nil) }

func dirSizeSkip(p string, skip func(rel string) bool) int64 {
	var total int64
	filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(p, q)
		if rel != "." && skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		var st syscall.Stat_t
		if syscall.Lstat(q, &st) == nil {
			total += st.Blocks * 512
		}
		return nil
	})
	return total
}

func human(b int64) string {
	switch {
	case b < 1<<10:
		return fmt.Sprintf("%d B", b)
	case b < 1<<20:
		return fmt.Sprintf("%.0f KB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	}
}
