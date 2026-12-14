package cwlexec

import (
	"io"
	"io/fs"
)

// WriteFS extends [fs.FS] with write operations for staging and output collection.
// Names follow [fs.FS] conventions: slash-separated, unrooted, no escaping "..".
type WriteFS interface {
	fs.FS
	Create(name string) (io.WriteCloser, error)
	MkdirAll(name string, perm fs.FileMode) error
	// Symlink creates newname as a symbolic link pointing at oldname.
	// oldname may be absolute (it is a symlink target, not an FS-relative name).
	Symlink(oldname, newname string) error
	Remove(name string) error
	Rename(oldname, newname string) error
}

// GlobFS is an optional [WriteFS] interface for glob pattern matching.
type GlobFS interface {
	Glob(pattern string) ([]string, error)
}

// SymlinkEvaluator is an optional [WriteFS] interface for resolving symlink chains.
type SymlinkEvaluator interface {
	EvalSymlinks(name string) (string, error)
}
