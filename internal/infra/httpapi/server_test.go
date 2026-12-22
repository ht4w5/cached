package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func h2cPriorKnowledgeClient() *http.Client {
	// Client-side h2c prior knowledge: UnencryptedHTTP2 without HTTP1.
	tr := &http.Transport{}
	tr.Protocols = &http.Protocols{}
	tr.Protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

func http1Client() *http.Client {
	return &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
}

func unixSocketClient(sock string) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

func TestServerSpeaksH2CAndHTTP1OnOneListener(t *testing.T) {
	body := "h2c and http/1.1 on one socket"
	srv := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}), Options{ListenAddr: "127.0.0.1:0", H2C: true})

	addr, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		<-serveErr
	})
	base := "http://" + addr.String()

	resp, err := http1Client().Get(base + "/file")
	if err != nil {
		t.Fatalf("HTTP/1.1 GET: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 1 {
		t.Errorf("HTTP/1.1 response proto = %d, want 1", resp.ProtoMajor)
	}
	if string(got) != body {
		t.Errorf("HTTP/1.1 body = %q, want %q", got, body)
	}

	resp, err = h2cPriorKnowledgeClient().Get(base + "/file")
	if err != nil {
		t.Fatalf("h2c GET: %v", err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("h2c response proto = %q, want HTTP/2.0", resp.Proto)
	}
	if string(got) != body {
		t.Errorf("h2c body = %q, want %q", got, body)
	}
}

func TestServeWithoutListenFails(t *testing.T) {
	srv := New(http.NotFoundHandler(), Options{ListenAddr: "127.0.0.1:0"})
	if err := srv.Serve(); err == nil {
		t.Fatal("Serve before Listen: want error, got nil")
	}
}

func TestListenRejectsBadTCPAddress(t *testing.T) {
	srv := New(http.NotFoundHandler(), Options{ListenAddr: "256.256.256.256:1"})
	if _, err := srv.Listen(); err == nil {
		t.Fatal("Listen on invalid address: want error, got nil")
	}
}

func TestUnixListenServesAndAppliesDefaultMode(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "cached.sock")
	body := "unix socket body"
	srv := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}), Options{ListenAddr: "unix:" + sock}) // default mode 0660 applies

	addr, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket (mode %v)", sock, fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != 0o660 {
		t.Errorf("socket mode = %o, want 660", perm)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		<-serveErr
	})

	resp, err := unixSocketClient(sock).Get("http://cached/file")
	if err != nil {
		t.Fatalf("GET over unix socket: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(got) != body {
		t.Fatalf("unix GET: status %d body %q", resp.StatusCode, got)
	}
	if addr.Network() != "unix" {
		t.Errorf("addr network = %q, want unix", addr.Network())
	}
}

func TestUnixListenAppliesConfiguredMode(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "cached.sock")
	srv := New(http.NotFoundHandler(), Options{ListenAddr: "unix:" + sock, UnixSocketMode: 0o640})
	if _, err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o640 {
		t.Errorf("socket mode = %o, want 640", perm)
	}
}

func TestUnixListenUnlinksStaleSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "cached.sock")
	// Leave behind a stale socket file, as a crash would.
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	stale.Close()

	srv := New(http.NotFoundHandler(), Options{ListenAddr: "unix:" + sock})
	addr, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen over stale socket: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	if addr.String() != sock {
		t.Errorf("addr = %q, want %q", addr.String(), sock)
	}
}

func TestUnixListenRefusesNonSocketPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "occupied")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := New(http.NotFoundHandler(), Options{ListenAddr: "unix:" + path})
	if _, err := srv.Listen(); err == nil {
		t.Fatal("Listen onto regular file: want error, got nil")
	}
}

func TestShutdownDrainsActiveRequestAndStopsAccepting(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, "drained")
	}), Options{ListenAddr: "127.0.0.1:0"})

	addr, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	base := "http://" + addr.String()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http1Client().Get(base + "/file")
		if err != nil {
			done <- result{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- result{body: string(b)}
	}()

	<-started // the request is now in flight and holding the handler

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- srv.Shutdown(ctx)
	}()

	// While draining, new connections are refused.
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr.String(), 200*time.Millisecond)
		if err != nil {
			break // listener is closed: accepting has stopped
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("new connections still accepted after Shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Let the in-flight download finish; it must complete with its body.
	close(release)
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("in-flight request: %v", res.err)
		}
		if res.body != "drained" {
			t.Errorf("in-flight body = %q, want %q", res.body, "drained")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish after release")
	}

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Errorf("Shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after drain")
	}

	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("Serve error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

func TestShutdownDeadlineForceClosesSlowTransfers(t *testing.T) {
	started := make(chan struct{})
	srv := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a slow multi-GiB download that never finishes.
		close(started)
		block := make(chan struct{})
		<-block
	}), Options{ListenAddr: "127.0.0.1:0"})
	addr, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	base := "http://" + addr.String()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	go func() {
		resp, err := http1Client().Get(base + "/slow")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started // the slow transfer is now in flight

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = srv.Shutdown(ctx)
	if err == nil {
		t.Fatal("Shutdown with unfinishable transfer: want deadline error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Shutdown took %v, want bounded by the deadline", elapsed)
	}

	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("Serve error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after forced close")
	}
}
