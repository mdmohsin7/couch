package main

import (
	"bytes"
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

// TV kernels older than 3.17 have no getrandom syscall, and newer Alpine programs
// (git, for one) fail without it. On those kernels couchd preloads a tiny shim into
// sandboxes that falls back to /dev/urandom. Source: compat/getrandom.c.
//
//go:embed compat-getrandom.so
var compatGetrandom []byte

const compatPath = "/usr/lib/couch/getrandom.so"

func kernelLacksGetrandom() bool {
	nr := map[string]uintptr{"arm": 384, "arm64": 278, "amd64": 318, "386": 355}[runtime.GOARCH]
	if nr == 0 {
		return false
	}
	var b [1]byte
	_, _, e := syscall.Syscall(nr, uintptr(unsafe.Pointer(&b[0])), 1, 1 /* GRND_NONBLOCK */)
	return e == syscall.ENOSYS
}

// installCompat puts the shim into the base image when this kernel needs it.
func installCompat() {
	if runtime.GOARCH != "arm" || !kernelLacksGetrandom() {
		return
	}
	dst := filepath.Join(baseDir(), compatPath)
	if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, compatGetrandom) {
		return
	}
	os.MkdirAll(filepath.Dir(dst), 0755)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, compatGetrandom, 0644); err != nil {
		log.Print("compat: ", err)
		return
	}
	os.Rename(tmp, dst)
	log.Print("kernel has no getrandom: sandboxes get the /dev/urandom fallback")
}

// compatEnv is added to a sandbox command's environment, from inside __enter.
func compatEnv(root string) []string {
	if !kernelLacksGetrandom() {
		return nil
	}
	if _, err := os.Stat(filepath.Join(root, compatPath)); err != nil {
		return nil
	}
	return []string{"LD_PRELOAD=" + compatPath}
}
