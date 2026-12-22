// Package domain holds the pure types and interfaces of cached. It imports
// nothing internal; infra packages implement these interfaces and the app
// package orchestrates them.
package domain

import (
	"io"
	"io/fs"
	"time"
)

// FileStat describes one origin file at the moment it was observed.
type FileStat struct {
	// Size is the file size in bytes.
	Size int64
	// ModTime is the file's modification time as reported by the origin.
	ModTime time.Time
	// IsDir reports whether the path names a directory.
	IsDir bool
}

// File is an open origin file: a seekable byte stream whose Stat reports
// the opened file's own metadata (the truth for the bytes being streamed).
type File interface {
	io.ReadSeekCloser

	Stat() (FileStat, error)
}

// FileSource is the origin: one fixed repository directory. Implementations
// must confine all access to the root by construction: absolute names and
// names that would escape the root (traversal or symlink) are rejected with
// an error matching fs.ErrNotExist. The empty name refers to the root
// directory itself.
type FileSource interface {
	// Open opens the file (or directory) at the root-relative name.
	Open(name string) (File, error)

	// Stat reports the file at name without opening it.
	Stat(name string) (FileStat, error)

	// ReadDir lists the directory at name. (Used by autoindex.)
	ReadDir(name string) ([]fs.DirEntry, error)
}
