// couchd turns a rooted LG webOS TV into a sandbox host for agents.
//
// Each sandbox is an Alpine root filesystem shared read-only by every box, with
// the box's own changes in a capped RAM disk (tmpfs). It is chrooted, runs as
// its own uid and sits in cgroups for memory/cpu limits and freezing. TV
// kernels have no KVM and usually no pid/net/user namespaces, so this is
// process-level isolation, not a VM.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const version = "0.3.0"

var cfg = struct {
	Home       string `json:"-"`                   // install dir: couchd, token, base/, snapshots/, boxes/
	Region     string `json:"region"`              // one TV = one region
	Port       string `json:"port"`                // listen address
	MaxRunning int    `json:"max_running"`         // running sandboxes at once
	SnapCapMB  int    `json:"snapshot_cap_mb"`     // total saved state allowed on the TV's storage
	MinFreeMB  int    `json:"min_free_storage_mb"` // never fill the TV's storage below this
	Mode       string `json:"mode"`                // "overlay" or "bind"; empty = detect
}{Region: "living-room", Port: ":7070", MaxRunning: 8, SnapCapMB: 100, MinFreeMB: 60}

var (
	token string
	self  string
)

const runDir = "/tmp/couch" // RAM: per-sandbox runtime, pid file, log

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "__enter":
			enter(os.Args[2:])
			return
		case "__file":
			fileHelper(os.Args[2:])
			return
		case "__apk":
			apkHelper(os.Args[2:])
			return
		case "version", "--version":
			println("couchd", version)
			return
		}
	}
	var err error
	if self, err = os.Executable(); err != nil {
		log.Fatal(err)
	}
	cfg.Home = filepath.Dir(self)
	if v := os.Getenv("COUCH_HOME"); v != "" {
		cfg.Home = v
	}
	if b, err := os.ReadFile(filepath.Join(cfg.Home, "config.json")); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			log.Fatal("config.json: ", err)
		}
	}
	if v := os.Getenv("COUCH_MODE"); v != "" {
		cfg.Mode = v
	}
	b, err := os.ReadFile(filepath.Join(cfg.Home, "token"))
	if err != nil || len(strings.TrimSpace(string(b))) < 16 {
		log.Fatal("missing token file ", filepath.Join(cfg.Home, "token"))
	}
	token = strings.TrimSpace(string(b))
	if _, err := os.Lstat(baseDir() + "/bin/sh"); err != nil {
		log.Fatal("no base image at ", baseDir())
	}
	os.MkdirAll(runDir+"/sb", 0755)
	os.WriteFile(runDir+"/home", []byte(cfg.Home+"\n"), 0644) // lets `couch connect` find the token
	os.MkdirAll(snapDir(), 0755)
	os.MkdirAll(boxDir(), 0755)
	for _, c := range cgCtrls {
		os.MkdirAll(filepath.Join(cgRoot, c, "couch"), 0755)
	}
	if cfg.Mode == "" {
		cfg.Mode = detectMode()
	}
	installCompat()
	host.init()
	recoverBoxes()
	go sampler()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "provider": "couch", "version": version, "region": cfg.Region, "mode": cfg.Mode})
	})
	mux.HandleFunc("GET /v1/stats", stats)
	mux.HandleFunc("POST /v1/sandboxes", auth(createH))
	mux.HandleFunc("GET /v1/sandboxes", auth(listH))
	mux.HandleFunc("GET /v1/sandboxes/{id}", auth(infoH))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", auth(deleteH))
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", auth(execH))
	mux.HandleFunc("POST /v1/sandboxes/{id}/apk", auth(apkH))
	mux.HandleFunc("PUT /v1/sandboxes/{id}/files", auth(putFile))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files", auth(getFile))
	mux.HandleFunc("POST /v1/sandboxes/{id}/pause", auth(func(w http.ResponseWriter, r *http.Request) { freezeH(w, r, true) }))
	mux.HandleFunc("POST /v1/sandboxes/{id}/unpause", auth(func(w http.ResponseWriter, r *http.Request) { freezeH(w, r, false) }))
	mux.HandleFunc("POST /v1/sandboxes/{id}/stop", auth(stopH))
	mux.HandleFunc("POST /v1/sandboxes/{id}/resume", auth(resumeH))
	mux.HandleFunc("POST /v1/sandboxes/{id}/fork", auth(forkH))
	mux.HandleFunc("POST /v1/sandboxes/{id}/snapshot", auth(snapshotH))
	mux.HandleFunc("GET /v1/snapshots", auth(snapListH))
	mux.HandleFunc("DELETE /v1/snapshots/{name}", auth(snapDeleteH))
	log.Printf("couchd %s on %s · region %s · mode %s · home %s", version, cfg.Port, cfg.Region, cfg.Mode, cfg.Home)
	log.Fatal(http.ListenAndServe(cfg.Port, mux))
}

func baseDir() string { return filepath.Join(cfg.Home, "base") }
func snapDir() string { return filepath.Join(cfg.Home, "snapshots") }
func boxDir() string  { return filepath.Join(cfg.Home, "boxes") }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			fail(w, 401, "unauthorized")
			return
		}
		h(w, r)
	}
}

func readJSON(r *http.Request, v any) { json.NewDecoder(r.Body).Decode(v) }
