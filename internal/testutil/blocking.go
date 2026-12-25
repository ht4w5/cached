// Package testutil provides shared test-only helpers for exercising
// in-flight cache reservations deterministically across test packages.
package testutil

import (
	"bytes"
	"io"
	"sync"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// BlockingFile is a domain.File whose Read blocks after Stat until its
// release channel is closed, holding a fill's reservation mid-read.
type BlockingFile struct {
	content []byte
	size    int64
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

// NewBlockingFile returns a BlockingFile reporting size n bytes and
// serving n deterministic bytes once released.
func NewBlockingFile(n int) *BlockingFile {
	return &BlockingFile{
		content: bytes.Repeat([]byte("h"), n),
		size:    int64(n),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (f *BlockingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: time.Unix(1_700_000_000, 0).UTC()}, nil
}

func (f *BlockingFile) Read(p []byte) (int, error) {
	f.once.Do(func() { close(f.started) })
	<-f.release
	if len(f.content) == 0 {
		return 0, io.EOF
	}
	n := copy(p, f.content)
	f.content = f.content[n:]
	return n, nil
}

func (f *BlockingFile) Seek(offset int64, whence int) (int64, error) { return offset, nil }
func (f *BlockingFile) Close() error                                 { return nil }

// HeldFill is one normal Fill blocked mid-read holding its reservation.
type HeldFill struct {
	File   *BlockingFile
	Done   chan struct{}
	Stored bool
	Err    error
}

// StartHeldFill starts Fill(key, BlockingFile(size)) in a goroutine.
// Call WaitStarted before relying on the reservation being held, and
// Release to let the fill finish.
func StartHeldFill(c *memorycache.Cache, key string, size int) *HeldFill {
	h := &HeldFill{File: NewBlockingFile(size), Done: make(chan struct{})}
	go func() {
		_, h.Stored, h.Err = c.Fill(key, h.File)
		close(h.Done)
	}()
	return h
}

// WaitStarted waits up to timeout for the fill to reach its Read, which
// means its reservation has been acquired.
func (h *HeldFill) WaitStarted(timeout time.Duration) bool {
	select {
	case <-h.File.started:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Release unblocks the fill's Read and waits up to timeout for the Fill
// call to return. It reports whether the fill completed in time.
func (h *HeldFill) Release(timeout time.Duration) bool {
	close(h.File.release)
	select {
	case <-h.Done:
		return true
	case <-time.After(timeout):
		return false
	}
}
