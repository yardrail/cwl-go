package salad

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// tenantTransport sends every request with an X-Tenant header.
type tenantTransport struct {
	tenant string
}

func (tt tenantTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("X-Tenant", tt.tenant)

	return http.DefaultTransport.RoundTrip(clone)
}

// TestDefaultFetchersShareNoResponses builds two built-in fetchers sending different credentials to a
// server that answers by them with a long max-age: without WithCacheDir neither sees the other's body.
func TestDefaultFetchersShareNoResponses(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")

		bodies := map[string]string{"A": "tenant A", "B": "tenant B"}
		writeAll(t, w, bodies[r.Header.Get("X-Tenant")])
	}))
	t.Cleanup(server.Close)

	for _, tenant := range []string{"A", "B"} {
		f := NewDefaultFetcher(WithHTTPClient(&http.Client{Transport: tenantTransport{tenant: tenant}}))

		body, err := f.FetchText(server.URL + "/doc.yml")
		if err != nil || string(body) != "tenant "+tenant {
			t.Errorf("tenant %s fetched %q (%v), want its own body", tenant, body, err)
		}
	}
}

func TestTheBuiltInFetcherBoundsTheBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeAll(t, w, strings.Repeat("x", 100))
	}))
	t.Cleanup(server.Close)

	_, err := NewDefaultFetcher(WithHTTPClient(server.Client()), WithMaxBodyBytes(10)).FetchText(server.URL)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Errorf("FetchText of 100 bytes with a 10 byte limit = %v, want ErrResponseTooLarge", err)
	}

	body, err := NewDefaultFetcher(WithHTTPClient(server.Client()), WithMaxBodyBytes(100)).FetchText(server.URL)
	if err != nil || len(body) != 100 {
		t.Errorf("FetchText at the limit = %d bytes, %v", len(body), err)
	}
}

func TestTheBuiltInFetcherBoundsRedirects(t *testing.T) {
	t.Parallel()

	// /n redirects to /n-1; /0 is the document.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil || n == 0 {
			writeAll(t, w, "id: doc\n")

			return
		}

		http.Redirect(w, r, "/"+strconv.Itoa(n-1), http.StatusFound)
	}))
	t.Cleanup(server.Close)

	cases := []struct {
		name    string
		opts    []FetcherOption
		hops    int
		refused bool
	}{
		{name: "the default follows a few", opts: nil, hops: DefaultMaxRedirects},
		{name: "past the default", opts: nil, hops: DefaultMaxRedirects + 1, refused: true},
		{name: "a lower limit", opts: []FetcherOption{WithMaxRedirects(1)}, hops: 2, refused: true},
		{name: "none at all", opts: []FetcherOption{WithMaxRedirects(0)}, hops: 1, refused: true},
	}

	for _, tc := range cases {
		_, err := NewDefaultFetcher(tc.opts...).FetchText(server.URL + "/" + strconv.Itoa(tc.hops))
		if got := errors.Is(err, ErrTooManyRedirects); got != tc.refused {
			t.Errorf("%s: FetchText over %d redirects = %v, want refused %t", tc.name, tc.hops, err, tc.refused)
		}
	}
}

func TestTheLimitOptionsTakeTheirExtremes(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeAll(t, w, "class: X\n")
	}))
	t.Cleanup(server.Close)

	body, err := NewDefaultFetcher(WithHTTPClient(server.Client()), WithMaxBodyBytes(math.MaxInt64)).
		FetchText(server.URL)
	if err != nil || string(body) != "class: X\n" {
		t.Errorf("FetchText with no practical limit = %q, %v, want the whole body", body, err)
	}

	body, err = NewDefaultFetcher(WithHTTPClient(nil)).FetchText(server.URL)
	if err != nil || string(body) != "class: X\n" {
		t.Errorf("FetchText with a nil client option = %q, %v, want the default client to fetch", body, err)
	}
}
