package cwlexec

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// This file holds the engine's built-in local-disk reading. Nothing else in the package reads the file
// system on a value's behalf; the guard in pkg/cwlcore/fetch_guard_test.go enforces it.

// LocalResolver returns the built-in [OutputResolver] for the local file system. It reads any path it is
// given, so it is for hosts that trust the documents and job orders they run, such as the commands in
// cmd/. It also resolves symbolic links ([SymlinkResolver]).
func LocalResolver() OutputResolver {
	return localResolver{}
}

// localResolver resolves paths via the local filesystem.
type localResolver struct{}

var _ SymlinkResolver = localResolver{}

func (localResolver) ResolveOutputFS(path string) (fs.FS, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}

	return NewLocalDirFS(filepath.Dir(abs)), filepath.Base(abs), nil
}

func (localResolver) ResolveOutputDirFS(path string) (fs.FS, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrNotDirectory, path)
	}

	return NewLocalDirFS(abs), nil
}

func (localResolver) ResolveSymlinks(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
