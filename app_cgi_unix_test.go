//go:build unix

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

// TestCGISubprocessWithConnectedSocketStdin reproduces LiteSpeed lscgid's CGI invocation,
// where FD 0 (stdin) is a connected Unix domain socket while GATEWAY_INTERFACE=CGI/1.1.
// The binary must run in CGI mode rather than calling fcgi.Serve on the connected socket.
func TestCGISubprocessWithConnectedSocketStdin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CGI binary build & subprocess test in -short mode")
	}

	wd, _ := filepath.Abs(".")
	siteDir := t.TempDir()
	for _, sub := range []string{"themes", "plugins"} {
		if err := os.Symlink(filepath.Join(wd, sub), filepath.Join(siteDir, sub)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(wd, "public", "admin"), filepath.Join(siteDir, "admin")); err != nil {
		t.Fatal(err)
	}

	cgiBin := filepath.Join(siteDir, "app.cgi")
	buildCmd := exec.Command("go", "build", "-o", cgiBin, ".")
	buildCmd.Dir = wd
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	cfg := core.DefaultConfig(siteDir)
	cfg.AppKey = core.GenerateKey()
	cfg.SessionSecret = core.GenerateKey()
	cfg.SkipStartupInit = true
	if err := core.WriteConfig(filepath.Join(siteDir, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}

	seedCmd := exec.Command(cgiBin, "-root", siteDir, "-cli", "seed", "-email", "lscgi@example.com", "-password", "cgi-password-123")
	if out, err := seedCmd.CombinedOutput(); err != nil {
		t.Fatalf("cli seed failed: %v\n%s", err, string(out))
	}

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	parentSock := os.NewFile(uintptr(fds[0]), "lscgid-parent")
	childSock := os.NewFile(uintptr(fds[1]), "lscgid-child")
	defer parentSock.Close()
	defer childSock.Close()

	// Close write half on parent side so GET request body hits EOF cleanly while FD 0 remains a connected socket.
	_ = syscall.Shutdown(fds[0], syscall.SHUT_WR)

	cmd := exec.Command(cgiBin)
	cmd.Stdin = childSock
	cmd.Env = []string{
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_PROTOCOL=HTTP/1.1",
		"REQUEST_METHOD=GET",
		"REQUEST_URI=/healthz",
		"SCRIPT_NAME=/app.cgi",
		"SCRIPT_FILENAME=" + cgiBin,
		"DOCUMENT_ROOT=" + siteDir,
		"HTTP_HOST=gallery.typedock.site",
		"HTTPS=on",
		"REMOTE_ADDR=203.0.113.10",
		"REMOTE_PORT=54321",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("LiteSpeed-style CGI execution failed: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "Status: 200 OK") || !strings.Contains(out, `"status":"ok"`) {
		t.Fatalf("expected 200 OK healthz response over connected-socket CGI, got:\n%s\nstderr:\n%s", out, stderr.String())
	}
}
