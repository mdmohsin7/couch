// couch: CLI for couch, sandboxes for agents hosted on rooted LG TVs.
// Every TV is a region.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const usage = `couch: sandboxes for agents, hosted on your rooted LG TV

setup
  couch connect <tv-ip> [--key PATH] [--port 22]   pair with a TV over root SSH
  couch regions                                    list paired TVs (* = default)
  couch forget <region>                            unpair a TV
  couch status                                     region health

sandboxes
  couch new [--name N] [--from SNAPSHOT|BOX] [--mem MB] [--disk MB]
  couch ls                                         list sandboxes
  couch info <box>
  couch exec <box> [--timeout S] [--detach] -- CMD run a command, streaming output
  couch sh <box>                                   simple interactive shell
  couch cp <src> <dst>                             copy a file; use box:/path for the sandbox side
  couch apk <box> add|del|search|info [PKG...]     install Alpine packages into one box
  couch host <box> <port>                          URL for a server running in a box (LAN)
  couch rm <box>... | --all                        delete sandboxes

state
  couch stop <box>                                 save to the TV's storage and free its RAM
  couch resume <box>                               bring a stopped box back
  couch fork <box> [--name N]                      copy a box (files, not processes)
  couch snapshot <box> <name>                      save a named snapshot
  couch snapshots                                  list snapshots
  couch rm-snapshot <name>
  couch pause|unpause <box>                        freeze / thaw every process in a box

global: --region NAME (or COUCH_REGION); COUCH_URL + COUCH_TOKEN override the config
`

type region struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	Host  string `json:"host"`
}

type config struct {
	Default string             `json:"default"`
	Regions map[string]*region `json:"regions"`
}

var (
	cfgPath string
	conf    config
	cur     *region
	curName string
)

func main() {
	home, _ := os.UserHomeDir()
	cfgPath = filepath.Join(home, ".config/couch/config.json")
	args := os.Args[1:]
	want := os.Getenv("COUCH_REGION")
	for i := 0; i < len(args); i++ { // pull out --region anywhere before "--"
		if args[i] == "--" {
			break
		}
		if args[i] == "--region" && i+1 < len(args) {
			want = args[i+1]
			args = append(args[:i], args[i+2:]...)
			i--
		}
	}
	loadConfig(home)
	if len(args) == 0 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, a := args[0], args[1:]
	switch cmd {
	case "connect":
		connect(a)
		return
	case "regions":
		regions()
		return
	case "forget":
		need(a, 1)
		if _, ok := conf.Regions[a[0]]; !ok {
			die("no region %q", a[0])
		}
		delete(conf.Regions, a[0])
		if conf.Default == a[0] {
			conf.Default = ""
			for n := range conf.Regions {
				conf.Default = n
				break
			}
		}
		saveConfig()
		fmt.Println("forgot region", a[0])
		return
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	}
	pick(want)
	switch cmd {
	case "new", "create":
		create(a)
	case "ls", "list":
		ls()
	case "info":
		need(a, 1)
		var b box
		call("GET", "/v1/sandboxes/"+a[0], nil, &b)
		j, _ := json.MarshalIndent(b, "", "  ")
		fmt.Println(string(j))
	case "exec", "run":
		os.Exit(execCmd(a))
	case "apk":
		os.Exit(apkCmd(a))
	case "sh", "ssh":
		need(a, 1)
		shell(a[0])
	case "cp", "scp":
		cp(a)
	case "put": // older spelling
		need(a, 2)
		dst := a[0] + ":/workspace/" + filepath.Base(a[1])
		if len(a) > 2 {
			dst = a[0] + ":" + a[2]
		}
		cp([]string{a[1], dst})
	case "get":
		need(a, 2)
		dst := "-"
		if len(a) > 2 {
			dst = a[2]
		}
		cp([]string{a[0] + ":" + a[1], dst})
	case "host":
		need(a, 2)
		h := cur.Host
		if h == "" {
			u, _ := url.Parse(cur.URL)
			h = u.Hostname()
		}
		fmt.Printf("http://%s:%s\n", h, a[1])
		fmt.Fprintf(os.Stderr, "sandboxes share the TV's network, so a server on port %s is reachable from your LAN at that address.\n", a[1])
	case "rm", "delete":
		rm(a)
	case "stop", "resume", "pause", "unpause":
		need(a, 1)
		for _, id := range a {
			var b box
			call("POST", "/v1/sandboxes/"+id+"/"+cmd, nil, &b)
			extra := ""
			if cmd == "stop" && b.Saved > 0 {
				extra = ", " + human(b.Saved) + " saved on the tv"
			}
			fmt.Printf("%s %s%s\n", b.Name, b.Status, extra)
		}
	case "fork":
		need(a, 1)
		in := map[string]any{}
		if len(a) > 2 && a[1] == "--name" {
			in["name"] = a[2]
		}
		var b box
		call("POST", "/v1/sandboxes/"+a[0]+"/fork", in, &b)
		fmt.Fprintf(os.Stderr, "forked %s → %s in %dms\n", a[0], b.Name, b.ReadyMs)
		fmt.Println(b.Name)
	case "snapshot":
		need(a, 2)
		var s struct {
			Name  string `json:"name"`
			Bytes int64  `json:"bytes"`
		}
		call("POST", "/v1/sandboxes/"+a[0]+"/snapshot", map[string]string{"name": a[1]}, &s)
		fmt.Printf("snapshot %s saved (%s). start from it: couch new --from %s\n", s.Name, human(s.Bytes), s.Name)
	case "snapshots":
		snapshots()
	case "rm-snapshot":
		need(a, 1)
		for _, n := range a {
			call("DELETE", "/v1/snapshots/"+n, nil, nil)
			fmt.Println("deleted snapshot", n)
		}
	case "status":
		status()
	default:
		die("unknown command %q\n\n%s", cmd, usage)
	}
}

// ---------- config & regions ----------

func loadConfig(home string) {
	if b, err := os.ReadFile(cfgPath); err == nil {
		json.Unmarshal(b, &conf)
	}
	if conf.Regions == nil {
		conf.Regions = map[string]*region{}
	}
}

func saveConfig() {
	os.MkdirAll(filepath.Dir(cfgPath), 0700)
	j, _ := json.MarshalIndent(conf, "", "  ")
	os.WriteFile(cfgPath, j, 0600)
}

func pick(want string) {
	if u, t := os.Getenv("COUCH_URL"), os.Getenv("COUCH_TOKEN"); u != "" && t != "" {
		cur, curName = &region{URL: u, Token: t}, "env"
		return
	}
	if want == "" {
		want = conf.Default
	}
	r, ok := conf.Regions[want]
	if !ok {
		if len(conf.Regions) == 0 {
			die("no TV paired yet. run: couch connect <tv-ip>")
		}
		die("no region %q. see: couch regions", want)
	}
	cur, curName = r, want
}

// connect reads the TV's token over root SSH (Homebrew Channel) and saves the region.
func connect(a []string) {
	need(a, 1)
	ip, key, port := a[0], "", "22"
	for i := 1; i+1 < len(a); i += 2 {
		switch a[i] {
		case "--key":
			key = a[i+1]
		case "--port":
			port = a[i+1]
		}
	}
	sshArgs := []string{"-o", "ConnectTimeout=8", "-o", "HostKeyAlgorithms=+ssh-rsa", "-o", "PubkeyAcceptedAlgorithms=+ssh-rsa", "-p", port}
	if key != "" {
		sshArgs = append(sshArgs, "-i", key)
	}
	sshArgs = append(sshArgs, "root@"+ip, `H=$(cat /tmp/couch/home 2>/dev/null || echo /home/root/couch); cat "$H/token"`)
	c := exec.Command("ssh", sshArgs...)
	c.Stdin, c.Stderr = os.Stdin, os.Stderr // allow a password prompt
	out, err := c.Output()
	tok := strings.TrimSpace(string(out))
	if err != nil || len(tok) < 16 {
		die("could not read the couch token from %s over SSH. is couch installed and running on the TV?", ip)
	}
	u := "http://" + ip + ":7070"
	var h struct {
		Region  string `json:"region"`
		Version string `json:"version"`
		Mode    string `json:"mode"`
	}
	resp, err := http.Get(u + "/v1/health")
	if err != nil {
		die("got the token, but couchd isn't answering on %s: %v", u, err)
	}
	json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	name := h.Region
	if name == "" {
		name = ip
	}
	conf.Regions[name] = &region{URL: u, Token: tok, Host: ip}
	if conf.Default == "" || len(conf.Regions) == 1 {
		conf.Default = name
	}
	saveConfig()
	fmt.Printf("connected to region %s (%s, couchd %s, %s mode)\ntry: couch new\n", name, ip, h.Version, h.Mode)
}

func regions() {
	if len(conf.Regions) == 0 {
		fmt.Println("no TVs paired. run: couch connect <tv-ip>")
		return
	}
	var ns []string
	for n := range conf.Regions {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	for _, n := range ns {
		mark := " "
		if n == conf.Default {
			mark = "*"
		}
		fmt.Printf("%s %-16s %s\n", mark, n, conf.Regions[n].URL)
	}
}

// ---------- http ----------

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "couch: "+f+"\n", a...)
	os.Exit(1)
}

func need(a []string, n int) {
	if len(a) < n {
		die("missing arguments\n\n%s", usage)
	}
}

func req(method, path string, body io.Reader) *http.Response {
	r, _ := http.NewRequest(method, cur.URL+path, body)
	r.Header.Set("Authorization", "Bearer "+cur.Token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		die("region %s unreachable (is the tv on?): %v", curName, err)
	}
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		b, _ := io.ReadAll(resp.Body)
		json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		die("%s", e.Error)
	}
	return resp
}

func call(method, path string, in any, out any) {
	var body io.Reader
	if in != nil {
		j, _ := json.Marshal(in)
		body = bytes.NewReader(j)
	}
	resp := req(method, path, body)
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
}

type box struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	MemMB    int     `json:"mem_mb"`
	DiskMB   int     `json:"disk_mb"`
	MemUsed  uint64  `json:"mem_used"`
	DiskUsed int64   `json:"disk_used"`
	CPU      float64 `json:"cpu_pct"`
	Procs    int     `json:"procs"`
	AgeS     int64   `json:"age_s"`
	ReadyMs  int64   `json:"ready_ms"`
	From     string  `json:"from,omitempty"`
	LastCmd  string  `json:"last_cmd"`
	Execs    int     `json:"execs"`
	Saved    int64   `json:"saved_bytes,omitempty"`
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

// ---------- commands ----------

func create(a []string) {
	in := map[string]any{}
	for i := 0; i < len(a); i += 2 {
		if i+1 >= len(a) {
			die("missing value for %s", a[i])
		}
		switch a[i] {
		case "--name":
			in["name"] = a[i+1]
		case "--from":
			in["from"] = a[i+1]
		case "--mem":
			n, _ := strconv.Atoi(a[i+1])
			in["mem_mb"] = n
		case "--disk":
			n, _ := strconv.Atoi(a[i+1])
			in["disk_mb"] = n
		default:
			die("unknown flag %s", a[i])
		}
	}
	var b box
	call("POST", "/v1/sandboxes", in, &b)
	how := "ready"
	if b.From != "" {
		how = "made from " + b.From + ","
	}
	fmt.Fprintf(os.Stderr, "sandbox %s %s in %dms · %d MB ram · %d MB disk · region %s\n", b.Name, how, b.ReadyMs, b.MemMB, b.DiskMB, curName)
	fmt.Println(b.Name)
}

func ls() {
	var bs []box
	call("GET", "/v1/sandboxes", nil, &bs)
	if len(bs) == 0 {
		fmt.Println("no sandboxes. the couch is empty.")
		return
	}
	fmt.Printf("%-14s %-8s %9s %13s %5s %5s  %s\n", "NAME", "STATUS", "RAM", "DISK", "CPU", "AGE", "LAST COMMAND")
	for _, b := range bs {
		lc := b.LastCmd
		if len(lc) > 38 {
			lc = lc[:37] + "…"
		}
		ram := fmt.Sprintf("%.0f/%dM", float64(b.MemUsed)/(1<<20), b.MemMB)
		disk := fmt.Sprintf("%.0f/%dM", float64(b.DiskUsed)/(1<<20), b.DiskMB)
		cpu := fmt.Sprintf("%.0f%%", b.CPU)
		if b.Status == "stopped" {
			ram, disk, cpu = "-", human(b.Saved)+" saved", "-"
		}
		fmt.Printf("%-14s %-8s %9s %13s %5s %5s  %s\n", b.Name, b.Status, ram, disk, cpu, age(b.AgeS), lc)
	}
}

func age(s int64) string {
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh", s/3600)
	default:
		return fmt.Sprintf("%dd", s/86400)
	}
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func execCmd(a []string) int {
	need(a, 2)
	id := a[0]
	in := map[string]any{}
	detach := false
	var cmd []string
loop:
	for i := 1; i < len(a); i++ {
		switch {
		case a[i] == "--":
			cmd = a[i+1:]
			break loop
		case a[i] == "--timeout" && i+1 < len(a):
			n, _ := strconv.Atoi(a[i+1])
			in["timeout_s"] = n
			i++
		case a[i] == "--detach" || a[i] == "-d":
			detach = true
		default:
			cmd = a[i:]
			break loop
		}
	}
	if len(cmd) == 0 {
		die("no command given")
	}
	line := strings.Join(cmd, " ")
	if detach {
		logf := fmt.Sprintf("/tmp/detached-%d.log", time.Now().Unix())
		line = fmt.Sprintf("nohup sh -c %s >%s 2>&1 </dev/null & echo \"started pid $!, output in %s\"", shq(line), logf, logf)
	}
	in["cmd"] = line
	return stream(id, in, os.Stdout, os.Stderr, os.Getenv("COUCH_QUIET") == "")
}

// apkCmd installs packages into one box. couchd runs apk for the box, since boxes have no root.
func apkCmd(a []string) int {
	need(a, 2)
	in := map[string]any{"op": a[1], "pkgs": a[2:]}
	return streamTo("/v1/sandboxes/"+a[0]+"/apk", a[0], in, os.Stdout, os.Stderr, os.Getenv("COUCH_QUIET") == "")
}

func stream(id string, in map[string]any, stdout, stderr io.Writer, footer bool) int {
	return streamTo("/v1/sandboxes/"+id+"/exec", id, in, stdout, stderr, footer)
}

func streamTo(path, id string, in map[string]any, stdout, stderr io.Writer, footer bool) int {
	j, _ := json.Marshal(in)
	resp := req("POST", path, bytes.NewReader(j))
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	code := 1
	for sc.Scan() {
		var ev struct {
			T       string `json:"t"`
			D       string `json:"d"`
			Code    int    `json:"code"`
			Ms      int64  `json:"ms"`
			Timeout bool   `json:"timeout"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.T {
		case "out":
			io.WriteString(stdout, ev.D)
		case "err":
			io.WriteString(stderr, ev.D)
		case "exit":
			code = ev.Code
			if ev.Timeout {
				fmt.Fprintln(os.Stderr, "couch: timed out")
			}
			if footer {
				fmt.Fprintf(os.Stderr, "\x1b[2m[%s · exit %d · %s]\x1b[0m\n", id, code, time.Duration(ev.Ms)*time.Millisecond)
			}
		}
	}
	return code
}

// shell runs one command per line and carries the working directory between
// lines. There is no terminal, so full-screen programs won't work.
func shell(id string) {
	cwd := "/workspace"
	const mark = "\x1e__couch_cwd__"
	fmt.Fprintf(os.Stderr, "couch sh %s (region %s). one command per line, ctrl-d to leave\n", id, curName)
	rd := bufio.NewScanner(os.Stdin)
	for {
		fmt.Fprintf(os.Stderr, "\x1b[33m%s\x1b[0m:%s$ ", id, cwd)
		if !rd.Scan() {
			fmt.Fprintln(os.Stderr)
			return
		}
		line := strings.TrimSpace(rd.Text())
		if line == "" {
			continue
		}
		if line == "exit" || line == "logout" {
			return
		}
		var out bytes.Buffer
		cmd := fmt.Sprintf("cd %s 2>/dev/null; %s\n__s=$?; printf '%s%%s\\n' \"$(pwd)\"; exit $__s", shq(cwd), line, mark)
		stream(id, map[string]any{"cmd": cmd, "timeout_s": 600}, &out, os.Stderr, false)
		s := out.String()
		if i := strings.LastIndex(s, mark); i >= 0 {
			cwd = strings.TrimSpace(s[i+len(mark):])
			s = s[:i]
		}
		os.Stdout.WriteString(s)
	}
}

func cp(a []string) {
	need(a, 2)
	src, dst := a[0], a[1]
	sb, sp, sRemote := splitBox(src)
	db, dp, dRemote := splitBox(dst)
	switch {
	case !sRemote && dRemote:
		f, err := os.Open(src)
		if err != nil {
			die("%v", err)
		}
		defer f.Close()
		st, _ := f.Stat()
		if st.IsDir() {
			die("copying folders isn't supported yet; tar it first")
		}
		if dp == "" || strings.HasSuffix(dp, "/") {
			dp += filepath.Base(src)
		}
		if !strings.HasPrefix(dp, "/") {
			dp = "/workspace/" + dp
		}
		q := "?path=" + url.QueryEscape(dp)
		if st.Mode()&0111 != 0 {
			q += "&exec=1"
		}
		resp := req("PUT", "/v1/sandboxes/"+db+"/files"+q, f)
		resp.Body.Close()
		fmt.Fprintf(os.Stderr, "%s → %s:%s (%s)\n", src, db, dp, human(st.Size()))
	case sRemote && !dRemote:
		resp := req("GET", "/v1/sandboxes/"+sb+"/files?path="+url.QueryEscape(sp), nil)
		defer resp.Body.Close()
		var w io.Writer = os.Stdout
		if dst != "-" {
			if fi, err := os.Stat(dst); err == nil && fi.IsDir() {
				dst = filepath.Join(dst, filepath.Base(sp))
			}
			f, err := os.Create(dst)
			if err != nil {
				die("%v", err)
			}
			defer f.Close()
			w = f
		}
		n, _ := io.Copy(w, resp.Body)
		if dst != "-" {
			fmt.Fprintf(os.Stderr, "%s:%s → %s (%s)\n", sb, sp, dst, human(n))
		}
	default:
		die("one side must be a sandbox (box:/path) and the other a local file")
	}
}

func splitBox(s string) (box, path string, remote bool) {
	if i := strings.Index(s, ":"); i > 0 && !strings.ContainsAny(s[:i], "/\\.") {
		return s[:i], s[i+1:], true
	}
	return "", s, false
}

func rm(a []string) {
	if len(a) == 1 && a[0] == "--all" {
		var bs []box
		call("GET", "/v1/sandboxes", nil, &bs)
		a = nil
		for _, b := range bs {
			a = append(a, b.ID)
		}
		if len(a) == 0 {
			fmt.Println("the couch is already empty.")
			return
		}
	}
	need(a, 1)
	for _, id := range a {
		var r struct{ Name string }
		call("DELETE", "/v1/sandboxes/"+id, nil, &r)
		fmt.Println("deleted", r.Name)
	}
}

func snapshots() {
	var r struct {
		Snapshots []struct {
			Name    string    `json:"name"`
			Box     string    `json:"box"`
			Created time.Time `json:"created"`
			Bytes   int64     `json:"bytes"`
		} `json:"snapshots"`
		Used int64 `json:"used_bytes"`
		Cap  int64 `json:"cap_bytes"`
	}
	call("GET", "/v1/snapshots", nil, &r)
	if len(r.Snapshots) == 0 {
		fmt.Println("no snapshots. make one: couch snapshot <box> <name>")
	} else {
		fmt.Printf("%-20s %-14s %9s  %s\n", "NAME", "FROM", "SIZE", "AGE")
		for _, s := range r.Snapshots {
			fmt.Printf("%-20s %-14s %9s  %s\n", s.Name, s.Box, human(s.Bytes), age(int64(time.Since(s.Created).Seconds())))
		}
	}
	fmt.Printf("saved state on the tv: %s of %s (includes stopped boxes)\n", human(r.Used), human(r.Cap))
}

func status() {
	var s struct {
		Region  string `json:"region"`
		Mode    string `json:"mode"`
		Version string `json:"version"`
		Host    struct {
			Cores    int     `json:"cores"`
			CPU      float64 `json:"cpu_pct"`
			MemTotal uint64  `json:"mem_total"`
			MemAvail uint64  `json:"mem_avail"`
			Uptime   int64   `json:"uptime_s"`
			Model    string  `json:"model"`
			Kernel   string  `json:"kernel"`
			Free     int64   `json:"storage_free"`
		} `json:"host"`
		Snaps     int64 `json:"snapshots_bytes"`
		SnapCap   int64 `json:"snapshot_cap_bytes"`
		Sandboxes []box `json:"sandboxes"`
	}
	call("GET", "/v1/stats", nil, &s)
	h := s.Host
	run := 0
	for _, b := range s.Sandboxes {
		if b.Status != "stopped" {
			run++
		}
	}
	fmt.Printf("region     %s (couchd %s, %s mode)\nhardware   %s · %d cores · linux %s\ncpu        %.0f%%\nmemory     %d MB free of %d MB\nstorage    %s saved of %s cap, %s free on the tv\nuptime     %s\nsandboxes  %d running, %d stopped\n",
		s.Region, s.Version, s.Mode, h.Model, h.Cores, h.Kernel, h.CPU, h.MemAvail>>20, h.MemTotal>>20,
		human(s.Snaps), human(s.SnapCap), human(h.Free), age(h.Uptime), run, len(s.Sandboxes)-run)
}
