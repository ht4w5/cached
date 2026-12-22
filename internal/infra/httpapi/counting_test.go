package httpapi

// The counting writer (ticket 03's trade-off note, resolved in ticket
// 09): it must count the body bytes actually delivered without hiding
// the ResponseWriter's io.ReaderFrom fast path — net/http's real
// response implements it, and it is the sendfile path for streamed
// origin files. The end-to-end counting is pinned by the admin stats
// tests over a real TCP server; these units pin the delegation itself.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// readFromRW is a ResponseWriter that implements io.ReaderFrom by
// copying through its own Write: the observable stand-in for
// net/http's response (the sendfile fast path).
type readFromRW struct {
	readFroms int // delegation marker: ReadFrom was entered
	writes    int
}

func (rw *readFromRW) Header() http.Header { return http.Header{} }
func (rw *readFromRW) Write(p []byte) (int, error) {
	rw.writes++
	return len(p), nil
}
func (rw *readFromRW) WriteHeader(int) {}

func (rw *readFromRW) ReadFrom(r io.Reader) (int64, error) {
	rw.readFroms++
	return io.Copy(struct{ io.Writer }{rw}, r) // never re-enter ReadFrom
}

func TestCountingWriterDelegatesReadFromAndCounts(t *testing.T) {
	content := "hello counting world"
	under := &readFromRW{}
	w := &countingWriter{ResponseWriter: under}

	n, err := w.ReadFrom(strings.NewReader(content))
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("ReadFrom returned %d, want %d", n, len(content))
	}
	if w.body != int64(len(content)) {
		t.Errorf("counted body = %d, want %d", w.body, len(content))
	}
	if under.readFroms != 1 {
		t.Errorf("underlying ReadFrom calls = %d, want 1 (the fast path must stay reachable)", under.readFroms)
	}
}

func TestCountingWriterCountsThroughPlainCopyWithoutReadFrom(t *testing.T) {
	content := "no fast path underneath"
	rec := httptest.NewRecorder()
	w := &countingWriter{ResponseWriter: rec}

	n, err := w.ReadFrom(strings.NewReader(content))
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if n != int64(len(content)) || w.body != int64(len(content)) {
		t.Errorf("ReadFrom n = %d counted = %d, want %d both", n, w.body, len(content))
	}
	if got := rec.Body.String(); got != content {
		t.Errorf("delivered body = %q, want %q", got, content)
	}
}
