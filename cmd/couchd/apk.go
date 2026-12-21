package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Sandboxes have no root, so they can't run apk themselves. couchd runs Alpine's own
// apk for them, as root but chrooted into that one sandbox, so packages land in the
// sandbox's writable layer (counted against its disk cap) and nowhere else.
//
// What keeps this safe:
//   - only package names: no paths (no local .apk files), no flags, no --allow-untrusted,
//     so everything comes signed from the repositories in the base image's /etc/apk;
//   - --no-scripts: package install scripts never run as root;
//   - the sandbox is frozen while apk runs, so nothing in it can race apk's writes;
//   - apk runs inside the sandbox's memory and cpu cgroups, so it can't starve the TV.

var pkgRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,99}([<>=~]{1,2}[A-Za-z0-9._+-]{1,60})?$`)

var apkOps = map[string]bool{"add": true, "del": true, "search": true, "info": true}

func apkH(w http.ResponseWriter, r *http.Request) {
	b := getBox(w, r)
	if b == nil {
		return
	}
	var req struct {
		Op   string   `json:"op"`
		Pkgs []string `json:"pkgs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !apkOps[req.Op] {
		fail(w, 400, "apk: use add, del, search or info")
		return
	}
	write := req.Op == "add" || req.Op == "del"
	if write && len(req.Pkgs) == 0 {
		fail(w, 400, "apk "+req.Op+": name at least one package")
		return
	}
	if len(req.Pkgs) > 32 {
		fail(w, 400, "apk: at most 32 packages at a time")
		return
	}
	for _, p := range req.Pkgs {
		if !pkgRe.MatchString(p) {
			fail(w, 400, fmt.Sprintf("apk: %q is not a package name. Only packages from Alpine's repositories can be installed", p))
			return
		}
	}
	if write && cfg.Mode == "bind" {
		fail(w, 409, "apk: installing packages needs overlayfs, and this TV runs couch in bind mode")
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
	b.op.Lock()
	defer b.op.Unlock()
	if write {
		if err := freeze(b.ID, true); err != nil {
			fail(w, 500, "apk: could not hold the sandbox still: "+err.Error())
			return
		}
		defer freeze(b.ID, false)
	}
	cmd := exec.Command(self, append([]string{"__apk", b.ID, b.root(), req.Op}, req.Pkgs...)...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	kill := func() {
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
	}
	streamProc(w, r, b, cmd, strings.TrimSpace("apk "+req.Op+" "+strings.Join(req.Pkgs, " ")), 900, kill)
}

// apkHelper runs as a root child of couchd: join the box's memory/cpu cgroups (not the
// freezer, which is frozen), chroot into the box and exec its apk.
func apkHelper(a []string) {
	// __apk id root op pkgs...
	if len(a) < 3 {
		os.Exit(111)
	}
	id, root, op, pkgs := a[0], a[1], a[2], a[3:]
	pid := strconv.Itoa(os.Getpid())
	for _, c := range []string{"memory", "cpu", "cpuacct"} {
		if err := writeStr(cg(c, id)+"/cgroup.procs", pid); err != nil {
			fmt.Fprintln(os.Stderr, "couch: cgroup:", err)
			os.Exit(111)
		}
	}
	if err := syscall.Chroot(root); err != nil {
		fmt.Fprintln(os.Stderr, "couch: chroot:", err)
		os.Exit(111)
	}
	syscall.Chdir("/")
	bin := "/sbin/apk"
	if _, err := os.Stat(bin); err != nil {
		bin = "/usr/bin/apk"
	}
	argv := []string{"apk", "--no-cache", "--no-progress"}
	if op == "add" || op == "del" {
		argv = append(argv, "--no-scripts")
	}
	argv = append(argv, op)
	argv = append(argv, pkgs...)
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C.UTF-8"}
	err := syscall.Exec(bin, argv, env)
	fmt.Fprintln(os.Stderr, "couch: apk:", err)
	os.Exit(127)
}
