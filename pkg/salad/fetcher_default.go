package salad

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// This file and httpcache.go are the built-in fetcher: the only salad code that reads the file system or
// the network. The guard in pkg/cwlcore/fetch_guard_test.go enforces it.

// httpTimeout bounds one HTTP fetch.
const httpTimeout = 30 * time.Second

// Defaults for the limits on one HTTP fetch.
const (
	// DefaultMaxBodyBytes is how large an HTTP response body the built-in fetcher reads by default.
	DefaultMaxBodyBytes = 16 << 20
	// DefaultMaxRedirects is how many HTTP redirects the built-in fetcher follows by default.
	DefaultMaxRedirects = 5
)

// ErrResponseTooLarge reports an HTTP response body over the fetcher's limit ([WithMaxBodyBytes]).
var ErrResponseTooLarge = errors.New("the response body is over the fetcher's size limit")

// ErrTooManyRedirects reports an HTTP fetch redirected more times than the fetcher follows
// ([WithMaxRedirects]).
var ErrTooManyRedirects = errors.New("the fetch was redirected too many times")

// FetcherOption configures a DefaultFetcher. Pass options to NewDefaultFetcher.
type FetcherOption func(*DefaultFetcher)

// WithCacheDir caches HTTP responses in dir, keyed by URL only. Without it (or with "") nothing is
// cached. Every fetcher given the same directory shares what is cached there, whatever its HTTP client
// sends, so give each set of credentials its own directory.
func WithCacheDir(dir string) FetcherOption {
	return func(f *DefaultFetcher) { f.cacheDir = dir }
}

// WithHTTPClient sets the client the fetcher makes HTTP requests with. The fetcher works on a copy, and
// sets the copy's CheckRedirect to its redirect limit only if the client has none of its own. A nil
// client is ignored: the fetcher keeps its default one.
func WithHTTPClient(c *http.Client) FetcherOption {
	return func(f *DefaultFetcher) {
		if c != nil {
			f.client = c
		}
	}
}

// WithMaxBodyBytes sets how large an HTTP response body the fetcher reads; a larger one fails with
// [ErrResponseTooLarge]. Zero or less means [DefaultMaxBodyBytes]; a limit of [math.MaxInt64] (or just
// under) is lowered by one, to a limit no response reaches.
func WithMaxBodyBytes(n int64) FetcherOption {
	return func(f *DefaultFetcher) { f.maxBody = n }
}

// WithMaxRedirects sets how many HTTP redirects the fetcher follows; one more fails with
// [ErrTooManyRedirects]. Zero refuses every redirect; less than zero means [DefaultMaxRedirects].
func WithMaxRedirects(n int) FetcherOption {
	return func(f *DefaultFetcher) { f.maxRedirects = n }
}

// DefaultFetcher serves file:// and http(s):// URLs. It is the built-in fetcher for hosts and tools that
// load documents from the file system and the web; nothing uses it unless it is passed in. It reads any
// file and follows redirects (up to a limit), so it is for trusted documents. HTTP responses are cached
// on disk only with [WithCacheDir].
type DefaultFetcher struct {
	client       *http.Client
	cacheDir     string
	maxBody      int64
	maxRedirects int
}

var _ Fetcher = (*DefaultFetcher)(nil)

// NewDefaultFetcher builds a fetcher for file:// and http(s):// URLs.
func NewDefaultFetcher(opts ...FetcherOption) *DefaultFetcher {
	f := &DefaultFetcher{
		client:       &http.Client{Transport: nil, CheckRedirect: nil, Jar: nil, Timeout: httpTimeout},
		cacheDir:     "",
		maxBody:      DefaultMaxBodyBytes,
		maxRedirects: DefaultMaxRedirects,
	}

	for _, opt := range opts {
		opt(f)
	}

	if f.maxBody <= 0 {
		f.maxBody = DefaultMaxBodyBytes
	}

	// Reading one byte past the limit is how an oversized body is detected, so the limit must leave room.
	f.maxBody = min(f.maxBody, math.MaxInt64-1)

	if f.maxRedirects < 0 {
		f.maxRedirects = DefaultMaxRedirects
	}

	client := *f.client
	if client.CheckRedirect == nil {
		client.CheckRedirect = f.checkRedirect
	}

	f.client = &client

	return f
}

// FetchText reads the document at u.
func (f *DefaultFetcher) FetchText(u string) ([]byte, error) {
	target, err := url.Parse(dropFragment(u))
	if err != nil {
		return nil, err
	}

	switch target.Scheme {
	case schemeFile:
		return os.ReadFile(filepath.FromSlash(target.Path))
	case schemeHTTP, schemeHTTPS:
		return f.fetchHTTP(target.String())
	default:
		return nil, Errorf(
			SourceLine{
				File:  u,
				Start: Position{Line: 0, Column: 0, Offset: 0},
				End:   Position{Line: 0, Column: 0, Offset: 0},
			},
			"unsupported URL scheme %q",
			target.Scheme,
		)
	}
}

// Exists reports whether anything is present at u. A malformed URL, a missing file or a failed HTTP
// fetch is absence, not an error.
func (f *DefaultFetcher) Exists(u string) (bool, error) {
	return f.exists(u), nil
}

// Normalize resolves ref against base into an absolute, normalized URL.
func (f *DefaultFetcher) Normalize(base, ref string) (string, error) {
	return normalizeURL(base, ref)
}

// exists is [DefaultFetcher.Exists] without the error, which the default fetcher never reports.
func (f *DefaultFetcher) exists(u string) bool {
	target, err := url.Parse(dropFragment(u))
	if err != nil {
		return false
	}

	switch target.Scheme {
	case schemeFile:
		_, statErr := os.Stat(filepath.FromSlash(target.Path))

		return statErr == nil
	case schemeHTTP, schemeHTTPS:
		_, fetchErr := f.fetchHTTP(target.String())

		return fetchErr == nil
	default:
		return false
	}
}

// normalizeURL resolves ref against base into an absolute URL.
func normalizeURL(base, ref string) (string, error) {
	return normalizeURLAbs(filepath.Abs, base, ref)
}

// checkRedirect refuses a redirect past the fetcher's limit.
func (f *DefaultFetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > f.maxRedirects {
		return fmt.Errorf("%w: %s after %d", ErrTooManyRedirects, req.URL, f.maxRedirects)
	}

	return nil
}
