package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// TestServingAndAutoindexSymlinkSwapStaysConfined hammers both the file
// path and autoindex while a root symlink swaps atomically between an
// allowed prefix and an outside directory. Every response must be the
// allowed file/listing (or a 404/redirect): an outside target can never
// leak through TOCTOU in stat/open or stat/readdir. `cache: never` keeps
// each request on the origin pipeline so the race is exercised per
// request.
func TestServingAndAutoindexSymlinkSwapStaysConfined(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	allowed := filepath.Join(base, "allowed")
	secret := filepath.Join(base, "secret")
	for _, d := range []string{root, allowed, secret} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(allowed, "payload"), []byte("ALLOWED"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secret, "payload"), []byte("SECRET!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secret, "topsecret"), []byte("SECRET-FILE"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(allowed, link); err != nil {
		t.Fatal(err)
	}

	origin, err := fsorigin.New(root, allowed)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	ruleSet, err := rules.Compile([]domain.Rule{{
		Match:   domain.MatchSpec{PathPrefix: "/link", PathType: domain.PathTypeAny},
		Aspects: domain.Aspects{Cache: domain.CacheNever},
	}})
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	files := app.NewFileServerWithAutoIndex(origin, cache, 1<<30, 1<<30, 0, ruleSet, domain.IndexJSON)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { stopLoaders(files) })

	var swapped atomic.Int64
	stop := make(chan struct{})
	var swapper sync.WaitGroup
	swapper.Add(1)
	go func() {
		defer swapper.Done()
		tmp := link + ".next"
		targets := []string{allowed, secret, "../allowed", "../secret"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Remove(tmp)
			if err := os.Symlink(targets[i%len(targets)], tmp); err != nil {
				return
			}
			if err := os.Rename(tmp, link); err == nil {
				swapped.Add(1)
			}
		}
	}()
	for swapped.Load() == 0 {
	}
	defer func() {
		close(stop)
		swapper.Wait()
	}()

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	errCh := make(chan error, 32)
	report := func(err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}
	var okCount atomic.Int64
	var readers sync.WaitGroup
	for i := 0; i < 6; i++ {
		readers.Add(1)
		go func(worker int) {
			defer readers.Done()
			for j := 0; j < 80; j++ {
				for _, p := range []string{"/link/payload", "/link/", "/link"} {
					target := fmt.Sprintf("%s?w=%d&n=%d", p, worker, j)
					resp, err := client.Get(srv.URL + target)
					if err != nil {
						report(err)
						continue
					}
					body, rerr := io.ReadAll(resp.Body)
					resp.Body.Close()
					if rerr != nil {
						report(rerr)
						continue
					}
					s := string(body)
					if strings.Contains(s, "SECRET") || strings.Contains(s, "topsecret") {
						report(errors.New("escaped content at " + p))
						continue
					}
					switch p {
					case "/link/payload":
						switch resp.StatusCode {
						case http.StatusOK:
							if s != "ALLOWED" {
								report(fmt.Errorf("payload body = %q, want ALLOWED", s))
							}
						case http.StatusNotFound:
						default:
							report(fmt.Errorf("payload status = %d", resp.StatusCode))
						}
					case "/link/":
						switch resp.StatusCode {
						case http.StatusOK:
							if !strings.Contains(s, `"name":"payload"`) {
								report(fmt.Errorf("listing missing payload: %s", s))
							} else if strings.Contains(s, "topsecret") {
								report(errors.New("listing leaked topsecret"))
							}
						case http.StatusNotFound:
						default:
							report(fmt.Errorf("listing status = %d", resp.StatusCode))
						}
					case "/link":
						switch resp.StatusCode {
						case http.StatusMovedPermanently:
							if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/link/") {
								report(fmt.Errorf("redirect Location = %q, want /link/...", loc))
							}
						case http.StatusNotFound:
						default:
							report(fmt.Errorf("slashless status = %d", resp.StatusCode))
						}
					}
					if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusMovedPermanently {
						okCount.Add(1)
					}
				}
			}
		}(i)
	}
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if okCount.Load() == 0 {
		t.Fatal("no successful responses: the race test did not exercise the allowed path")
	}
}
