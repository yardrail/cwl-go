package salad

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"path/filepath"
	"strings"
)

// URL schemes the fetchers serve.
const (
	schemeFile  = "file"
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// errEmptyReference is returned when a document reference is the empty string.
var errEmptyReference = errors.New("empty document reference")

// ErrFetchDenied reports a document fetch that the loader's fetcher refused. [DenyFetcher] returns it
// for every fetch, and a loader built without a fetcher uses DenyFetcher.
var ErrFetchDenied = errors.New("fetching documents is denied")

// Fetcher retrieves raw document text for a URL. Every document a [Loader] reads, and every existence
// check of link validation, goes through its Fetcher. Must be safe for concurrent use.
type Fetcher interface {
	// FetchText returns the raw bytes of the document at docURL. The URL is
	// always one that Normalize produced.
	FetchText(docURL string) ([]byte, error)
	// Exists reports whether anything is present at docURL. A non-nil error means the fetcher could not
	// or would not check, such as [ErrFetchDenied]; the link is then reported with that cause.
	Exists(docURL string) (bool, error)
	// Normalize resolves ref against base and returns the canonical document URL.
	Normalize(base, ref string) (string, error)
}

// DenyFetcher returns a fetcher that fetches nothing: FetchText and Exists fail with [ErrFetchDenied]
// wrapped with the URL. Normalize resolves references without I/O; a relative path with no absolute base
// to resolve against (which would need the working directory) also fails with ErrFetchDenied.
func DenyFetcher() Fetcher {
	return denyFetcher{}
}

// denyFetcher is the fetcher [DenyFetcher] returns.
type denyFetcher struct{}

// FetchText refuses to read u.
func (denyFetcher) FetchText(u string) ([]byte, error) {
	return nil, fmt.Errorf("%w: %s", ErrFetchDenied, u)
}

// Exists refuses to check u.
func (denyFetcher) Exists(u string) (bool, error) {
	return false, fmt.Errorf("%w: %s", ErrFetchDenied, u)
}

// Normalize resolves ref against base without reading the working directory.
func (denyFetcher) Normalize(base, ref string) (string, error) {
	return normalizeURLAbs(denyAbs, base, ref)
}

// denyAbs stands in for [filepath.Abs] in [denyFetcher.Normalize]: making a relative path absolute reads
// the working directory, which a denying fetcher does not do.
func denyAbs(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}

	return "", fmt.Errorf("%w: resolving the relative path %q needs the working directory", ErrFetchDenied, p)
}

// FSFetcher serves documents from an [fs.FS] mounted at a synthetic base URL.
type FSFetcher struct {
	fsys fs.FS
	base string
}

var _ Fetcher = (*FSFetcher)(nil)

// NewFSFetcher mounts fsys at base (must be an absolute URL ending in "/").
func NewFSFetcher(fsys fs.FS, base string) *FSFetcher {
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}

	return &FSFetcher{fsys: fsys, base: base}
}

// FetchText reads the document at u out of the mounted file system.
func (f *FSFetcher) FetchText(u string) ([]byte, error) {
	name, ok := f.path(u)
	if !ok {
		return nil, Errorf(
			SourceLine{
				File:  u,
				Start: Position{Line: 0, Column: 0, Offset: 0},
				End:   Position{Line: 0, Column: 0, Offset: 0},
			},
			"%s is not under the mount point %s",
			u,
			f.base,
		)
	}

	return fs.ReadFile(f.fsys, name)
}

// Exists reports whether the mounted file system holds anything at u.
func (f *FSFetcher) Exists(u string) (bool, error) {
	name, ok := f.path(u)
	if !ok {
		return false, nil
	}

	_, err := fs.Stat(f.fsys, name)

	return err == nil, nil
}

// Normalize resolves ref against base, defaulting to the mount point. It does not read the working
// directory: a scheme-less relative base is an error.
func (f *FSFetcher) Normalize(base, ref string) (string, error) {
	if base == "" {
		base = f.base
	}

	return normalizeURLAbs(denyAbs, base, ref)
}

// path maps a document URL to a path inside the mounted file system.
func (f *FSFetcher) path(u string) (string, bool) {
	rest, ok := strings.CutPrefix(dropFragment(u), f.base)
	if !ok || rest == "" {
		return "", false
	}

	return rest, true
}

// normalizeURLAbs resolves ref against base into an absolute URL, making a scheme-less path absolute
// with abs.
func normalizeURLAbs(abs func(string) (string, error), base, ref string) (string, error) {
	if ref == "" {
		return "", errEmptyReference
	}

	if hasScheme(ref) {
		return cleanURL(ref)
	}

	if base == "" {
		return pathToURLAbs(abs, ref)
	}

	baseURL, err := pathToURLAbs(abs, base)
	if err != nil {
		return "", err
	}

	return cleanURL(resolveReference(baseURL, ref))
}

// pathToURLAbs turns a filesystem path into an absolute file:// URL.
func pathToURLAbs(abs func(string) (string, error), p string) (string, error) {
	if hasScheme(p) {
		return cleanURL(p)
	}

	resolved, err := abs(p)
	if err != nil {
		return "", err
	}

	u := url.URL{
		Scheme:      schemeFile,
		Opaque:      "",
		User:        nil,
		Host:        "",
		Path:        filepath.ToSlash(resolved),
		RawPath:     "",
		RawQuery:    "",
		Fragment:    "",
		RawFragment: "",
		ForceQuery:  false,
		OmitHost:    false,
	}

	return u.String(), nil
}

// cleanURL normalizes a URL for consistent cache keys.
func cleanURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}

	if u.Path != "" {
		cleaned := path.Clean(u.Path)
		if strings.HasSuffix(u.Path, "/") && !strings.HasSuffix(cleaned, "/") {
			cleaned += "/"
		}

		u.Path = cleaned
		u.RawPath = ""
	}

	return u.String(), nil
}

// dropFragment removes a URL's fragment identifier.
func dropFragment(u string) string {
	base, _, _ := strings.Cut(u, "#")

	return base
}
