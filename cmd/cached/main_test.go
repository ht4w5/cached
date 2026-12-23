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

	"github.com/ht4w5/cached/internal/identity"
	"github.com/ht4w5/cached/internal/infra/config"
)

// TestMain lets the test binary act as a real `cached` child process: the
// subprocess test re-executes os.Args[0] with CACHED_TEST_CHILD=1 and the
// flags in CACHED_TEST_ARGS, so the genuine signal wiring (NotifyContext →
// Run → exit 0) is exercised, not a stub.
func TestMain(m *testing.M) {
	// Flags-only runs must stay deterministic: never let the test process
	// probe the machine's real default config path (./config.yaml).
	config.DefaultPath = filepath.Join(os.TempDir(), "cached-test-no-default-config.yaml")
	_ = os.Remove(config.DefaultPath)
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
		if out, want := stdout.String(), identity.Summary()+"\n"; out != want {
			t.Errorf("%s: stdout = %q, want %q", flag, out, want)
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
	for _, want := range []string{
		`"message":"starting"`,
		`"version":"` + identity.Version() + `"`,
		`"commit":"` + identity.Commit() + `"`,
		`"build_date":"` + identity.BuildDate() + `"`,
		`"dirty":"` + identity.Dirty() + `"`,
		`"go_version":"` + identity.GoVersion() + `"`,
		`"platform":"` + identity.Platform() + `"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("stderr missing startup identity field %s: %q", want, logs)
		}
	}
}

func TestRepeatDownloadsAreServedFromRam(t *testing.T) {
	// End to end through the real wiring — flags -> config -> cache ->
	// handler: the warm-up request fills the cache, and every download
	// after that is answered from RAM (the cache-core slice's headline
	// behavior, observed at the process boundary).
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-r", repo, "-l", "unix:" + sock, "--cache-size", "1MiB"}, &stdout, &stderr)
	}()

	client := unixSocketClient(sock)
	waitForServer(t, client, "http://cached/file.txt") // the filling request

	for i := 0; i < 2; i++ {
		resp, err := client.Get("http://cached/file.txt")
		if err != nil {
			t.Fatalf("GET %d: %v", i+1, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			t.Fatalf("GET %d: read body: %v", i+1, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %d: status = %d, want 200", i+1, resp.StatusCode)
		}
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Errorf("GET %d: Cached-Status = %q, want HIT", i+1, got)
		}
		if len(body) != 1000 {
			t.Errorf("GET %d: body length = %d, want 1000", i+1, len(body))
		}
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
}

func TestRepoSyncServesStaleFreshBytes(t *testing.T) {
	// End to end through the real wiring — flags -> config -> cache ->
	// handler -> revalidation: after a repo sync mutates a cached file
	// in place, the next download answers STALE with the fresh bytes
	// and the one after that is a HIT (the freshness slice's headline
	// behavior, observed at the process boundary).
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-r", repo, "-l", "unix:" + sock, "--cache-size", "1MiB"}, &stdout, &stderr)
	}()

	client := unixSocketClient(sock)
	waitForServer(t, client, "http://cached/file.txt") // the filling request

	// The sync: same path, different bytes and mtime.
	synced := "after the sync: different bytes, different length"
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte(synced), 0o644); err != nil {
		t.Fatal(err)
	}
	newMod := time.Now().Add(time.Hour).UTC()
	if err := os.Chtimes(filepath.Join(repo, "file.txt"), newMod, newMod); err != nil {
		t.Fatal(err)
	}

	resp, err := client.Get("http://cached/file.txt")
	if err != nil {
		t.Fatalf("GET after sync: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after sync: status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Errorf("GET after sync Cached-Status = %q, want STALE", got)
	}
	if string(body) != synced {
		t.Error("GET after sync served bytes that are not the fresh origin content")
	}

	resp, err = client.Get("http://cached/file.txt")
	if err != nil {
		t.Fatalf("GET after STALE: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("GET after STALE Cached-Status = %q, want HIT", got)
	}
	if string(body) != synced {
		t.Error("GET after STALE served bytes that are not the fresh origin content")
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
}

// writeMainConfig writes a YAML config file and returns its path.
func writeMainConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigFileDrivesServerAndIsLogged(t *testing.T) {
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")
	path := writeMainConfig(t, "server:\n  listen: unix:"+sock+"\n  root: "+repo+"\n")

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-c", path}, &stdout, &stderr)
	}()

	client := unixSocketClient(sock)
	waitForServer(t, client, "http://cached/file.txt")

	// The config file load is logged with the effective listen address.
	logs := stderr.String()
	if !strings.Contains(logs, `"message":"config loaded"`) {
		t.Errorf("stderr missing config-loaded log: %q", logs)
	}
	if !strings.Contains(logs, `"config_file":"`+path+`"`) {
		t.Errorf("config-loaded log missing the file path: %q", logs)
	}
	if !strings.Contains(logs, `"listen":"unix:`+sock+`"`) {
		t.Errorf("config-loaded log missing effective listen: %q", logs)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
}

func TestListenFlagBeatsConfigListen(t *testing.T) {
	repo := newCLIRepo(t)
	configSock := filepath.Join(t.TempDir(), "from-config.sock")
	flagSock := filepath.Join(t.TempDir(), "from-flag.sock")
	path := writeMainConfig(t, "server:\n  listen: unix:"+configSock+"\n  root: "+repo+"\n")

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-c", path, "-l", "unix:" + flagSock}, &stdout, &stderr)
	}()

	// The flag address is the one that serves; the config address never
	// would have answered.
	waitForServer(t, unixSocketClient(flagSock), "http://cached/file.txt")
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
	if !strings.Contains(stderr.String(), `"listen":"unix:`+flagSock+`"`) {
		t.Errorf("config-loaded log shows %q, want the flag's address", stderr.String())
	}
}

func TestCheckConfigExitsZeroWithoutServing(t *testing.T) {
	repo := newCLIRepo(t)
	path := writeMainConfig(t, "server:\n  listen: 127.0.0.1:8080\n  root: "+repo+"\nhttp:\n  read_timeout: 45s\n")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-c", path, "--check-config"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "config OK") {
		t.Errorf("stdout = %q, want a config OK confirmation", stdout.String())
	}
	if out := stderr.String(); strings.Contains(out, "listening") {
		t.Errorf("--check-config started serving: %q", out)
	}
}

func TestCheckConfigReportsCacheCouplingWarning(t *testing.T) {
	repo := newCLIRepo(t)
	path := writeMainConfig(t, "server:\n  root: "+repo+"\ncache:\n  max_size: 40GiB\n  shards: 8\n  max_entry_size: 6GiB\n")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-c", path, "--check-config"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "config OK") {
		t.Errorf("stdout = %q, want config OK", stdout.String())
	}
	warn := stderr.String()
	for _, want := range []string{"cached: warning:", "cache.max_entry_size", "effective per-shard object limit"} {
		if !strings.Contains(warn, want) {
			t.Errorf("stderr = %q, want warning containing %q", warn, want)
		}
	}
}

func TestRunLogsCacheCouplingWarningAtStartup(t *testing.T) {
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")
	path := writeMainConfig(t, "server:\n  listen: unix:"+sock+"\n  root: "+repo+"\ncache:\n  max_size: 1GiB\n  shards: 32\n  max_entry_size: 1GiB\n")

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-c", path}, &stdout, &stderr)
	}()

	waitForServer(t, unixSocketClient(sock), "http://cached/file.txt")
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
	for _, want := range []string{`"level":"warn"`, "cache.max_entry_size", "effective per-shard object limit"} {
		if !strings.Contains(logs, want) {
			t.Errorf("stderr = %q, want startup warning containing %q", logs, want)
		}
	}
}

func TestCheckConfigWithInvalidFileFails(t *testing.T) {
	path := writeMainConfig(t, "server:\n  root: /srv/mirror\nhttp:\n  read_timeout: soonish\n")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-c", path, "--check-config"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "http.read_timeout") {
		t.Errorf("stderr = %q, want the offending key", stderr.String())
	}
}

func TestMissingConfigFileIsAClearStartupError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-c", missing, "-r", newCLIRepo(t)}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	for _, want := range []string{"config file", missing} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want mentioning %q", stderr.String(), want)
		}
	}
}

func TestCacheSizeFlagIsValidated(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-r", newCLIRepo(t), "--cache-size", "bogus"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure")
	}
	if !strings.Contains(stderr.String(), "--cache-size") {
		t.Errorf("stderr = %q, want naming --cache-size", stderr.String())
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

func TestCheckConfigRejectsInvalidRules(t *testing.T) {
	// User story 17 at the CLI boundary: --check-config must exercise
	// rule compilation too — a typo'd pattern is a startup error naming
	// the offending rule, never a silent "no rules matched" deploy.
	repo := newCLIRepo(t)
	path := writeMainConfig(t, "server:\n  root: "+repo+"\nrules:\n  - match: { path_regex: '^/pool/([a-' }\n")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-c", path, "--check-config"}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit code = 0, want failure on the invalid rule")
	}
	for _, want := range []string{"rules[0]", "path_regex"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want naming %q", stderr.String(), want)
		}
	}
	if strings.Contains(stdout.String(), "config OK") {
		t.Error("stdout reported config OK despite the invalid rule")
	}
}

func TestAdminListenerServesHealthzAndMetrics(t *testing.T) {
	// The full wiring, as a real child process: with admin.listen set,
	// a second listener hosts the control plane alongside the main one,
	// both rise and fall with one signal, and the exposition reflects
	// what the main listener actually served.
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")
	adminSock := filepath.Join(t.TempDir(), "cached-admin.sock")
	path := writeMainConfig(t, "server:\n  listen: unix:"+sock+"\n  root: "+repo+"\nadmin:\n  listen: unix:"+adminSock+"\n")

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"CACHED_TEST_CHILD=1",
		"CACHED_TEST_ARGS=-c "+path,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	// One real download through the main listener, then the admin
	// plane must report it.
	waitForServer(t, unixSocketClient(sock), "http://cached/file.txt")

	admin := unixSocketClient(adminSock)
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := admin.Get("http://cached/healthz")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"ok"`) {
				break
			}
		}
		if time.Now().After(deadline) {
			// Let the child drain and exit before touching its stderr
			// buffer (reading a live bytes.Buffer races the copier).
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("admin listener did not come up (stderr %q)", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	resp, err := admin.Get("http://cached/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	exposition := string(body)
	for _, want := range []string{
		`cached_responses_total{decision="miss"}`,
		`cached_bytes_served_total{source="cache"}`,
		`cached_request_duration_seconds_bucket{decision="miss"`,
		`cached_shard_accounted_bytes{shard="0"}`,
		"cached_reconcile_drift_total",
	} {
		if !strings.Contains(exposition, want) {
			t.Errorf("/metrics exposition missing %s\nexposition:\n%s", want, exposition)
		}
	}
	if strings.Contains(exposition, "file.txt") {
		t.Errorf("/metrics exposition carries a per-file series:\n%s", exposition)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal SIGTERM: %v", err)
	}
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("exit code after SIGTERM = %d, want 0 (stderr %q)", exitErr.ExitCode(), stderr.String())
	}
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.Contains(stderr.String(), "admin listening") {
		t.Errorf("child stderr missing the admin listening log: %q", stderr.String())
	}
}

func TestSweepsStartWithTheServerAndStopOnShutdown(t *testing.T) {
	// The self-audit sweeps ride the process lifecycle (ticket 10):
	// started from the config file's cache keys alongside the servers,
	// logged with their cadences, and stopped cleanly on shutdown —
	// the stop must not hang the exit.
	repo := newCLIRepo(t)
	sock := filepath.Join(t.TempDir(), "cached.sock")
	path := writeMainConfig(t, `
server:
  listen: unix:`+sock+`
  root: `+repo+`
cache:
  reconcile_interval: 40ms
  integrity_check: true
  integrity_interval: 40ms
`)

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-c", path}, &stdout, &stderr)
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
		t.Fatal("run did not return after context cancel (sweep stop hung the shutdown?)")
	}

	logs := stderr.String()
	for _, want := range []string{
		`"message":"reconcile sweep started"`,
		`"message":"integrity sweep started"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("stderr missing %s: %q", want, logs)
		}
	}
	// The integrity mode really reached the cache through the config:
	// the sweep start log carries the cadence the file configured.
	if !strings.Contains(logs, `"interval":40`) {
		t.Errorf("sweep start logs missing the configured 40ms cadence: %q", logs)
	}
}
