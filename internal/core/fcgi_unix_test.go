//go:build unix

package core

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsListeningSocketFD(t *testing.T) {
	// 1. Listening Unix socket (like Apache mod_fcgid) -> true
	sockPath := filepath.Join(t.TempDir(), "fcgi.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer ln.Close()
	lnFile, err := ln.(*net.UnixListener).File()
	if err != nil {
		t.Fatalf("UnixListener.File: %v", err)
	}
	defer lnFile.Close()
	if !isListeningSocketFD(int(lnFile.Fd())) {
		t.Fatal("expected listening Unix socket to be detected as listening socket")
	}

	// 2. Connected Unix socketpair (like LiteSpeed lscgid CGI stdin) -> false
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer syscall.Close(fds[0])
	defer syscall.Close(fds[1])
	if isListeningSocketFD(fds[0]) {
		t.Fatal("expected connected Unix socketpair NOT to be detected as listening FastCGI socket")
	}

	// 3. Anonymous pipe (like Apache mod_cgi stdin) -> false
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()
	if isListeningSocketFD(int(r.Fd())) {
		t.Fatal("expected pipe NOT to be detected as listening FastCGI socket")
	}
}
