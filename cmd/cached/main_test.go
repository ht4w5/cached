package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary act as a real `cached` child process: the
// subprocess test re-executes os.Args[0] with CACHED_TEST_CHILD=1 and the
// flags in CACHED_TEST_ARGS, so the genuine signal wiring (NotifyContext →
// Run → exit 0) is exercised, not a stub.
func TestMain(m *testing.M) {
	if os.Getenv("CACHED_TEST_CHILD") == "1" {
		os.Args = append([]string{"cached"}, strings.Fields(os.Getenv("CACHED_TEST_ARGS"))...)
		os.Exit(mainExit())
	}
	os.Exit(m.Run())
}

// newCLIRepo creates a small fixture repository.
func newCLIRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	content := strings.Repeat("0123456789", 100) // 1000 bytes
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func unixSocketClient(sock string) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

// waitForServer polls GET /file.txt over the socket until the server answers.
func waitForServer(t *testing.T, client *http.Client, url string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK && len(body) == 1000 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not come up in time")
}

func TestVersionFlagPrintsVersion(t *testing.T) {
	for _, flag := range []string{"-v", "--version"} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{flag}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("%s: exit code = %d, want 0 (stderr %q)", flag, code, stderr.String())
		}
		if out := stdout.String(); !strings.HasPrefix(out, "cached version") {
			t.Errorf("%s: stdout = %q, want a version line", flag, out)
		}
	}
}

func TestHelpFlagPrintsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-h"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// pflag writes usage to the flag set's output; help must exit 0 either way.
	if out := stderr.String(); !strings.Contains(out, "Usage") || !strings.Contains(out, "--root") {
		t.Errorf("usage output = %q, want usage mentioning --root", out)
	}
}

func TestUnknownFlagFailsStartup(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--bogus-flag"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "unknown flag") {
		t.Errorf("stderr = %q, want unknown-flag error", stderr.String())
	}
}

func TestRootIsRequired(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-l", "127.0.0.1:0"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "--root") {
		t.Errorf("stderr = %q, want --root requirement", stderr.String())
	}
}

func TestInvalidLogLevelFailsStartup(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-r", newCLIRepo(t), "--log-level", "loud"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "log level") {
		t.Errorf("stderr = %q, want log level error", stderr.String())
	}
}

func TestInvalidLogFormatFailsStartup(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-r", newCLIRepo(t), "--log-format", "xml"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "log format") {
		t.Errorf("stderr = %q, want log format error", stderr.String())
	}
}

func TestMissingRootDirectoryFailsStartup(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-repo")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-r", missing, "-l", "127.0.0.1:0"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "cached") {
		t.Errorf("stderr = %q, want an error mentioning the problem", stderr.String())
	}
}

func TestBadListenAddressFailsStartup(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-r", newCLIRepo(t), "-l", "not an address"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "listen") {
		t.Errorf("stderr = %q, want listen error", stderr.String())
	}
}

func TestRunServesFilesAndStopsOnContextCancel(t *testing.T) {
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-r", repo, "-l", "unix:" + sock}, &stdout, &stderr)
	}()

	client := unixSocketClient(sock)
	waitForServer(t, client, "http://cached/file.txt")

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}

	logs := stderr.String()
	if !strings.Contains(logs, `"message":"listening"`) {
		t.Errorf("stderr missing listening log: %q", logs)
	}
	if !strings.Contains(logs, `"message":"stopped"`) {
		t.Errorf("stderr missing stopped log: %q", logs)
	}
}

func TestSIGTERMShutsDownCleanly(t *testing.T) {
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"CACHED_TEST_CHILD=1",
		"CACHED_TEST_ARGS=-r "+repo+" -l unix:"+sock,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	waitForServer(t, unixSocketClient(sock), "http://cached/file.txt")

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal SIGTERM: %v", err)
	}
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("exit code after SIGTERM = %d, want 0 (stderr %q)", exitErr.ExitCode(), stderr.String())
	}
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.Contains(stderr.String(), `"message":"listening"`) {
		t.Errorf("child stderr missing listening log: %q", stderr.String())
	}
}
