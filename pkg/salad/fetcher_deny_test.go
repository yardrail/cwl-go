package salad

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDenyFetcherRefusesEveryFetch(t *testing.T) {
	t.Parallel()

	f := DenyFetcher()

	_, err := f.FetchText("http://example.com/doc.yml")
	if !errors.Is(err, ErrFetchDenied) || !strings.Contains(err.Error(), "http://example.com/doc.yml") {
		t.Errorf("FetchText = %v, want ErrFetchDenied naming the URL", err)
	}

	ok, err := f.Exists("file:///etc/hosts")
	if ok || !errors.Is(err, ErrFetchDenied) || !strings.Contains(err.Error(), "file:///etc/hosts") {
		t.Errorf("Exists = %v, %v, want false and ErrFetchDenied naming the URL", ok, err)
	}
}

func TestDenyFetcherNormalizesWithoutTheWorkingDirectory(t *testing.T) {
	t.Parallel()

	f := DenyFetcher()

	const ref = "c.cwl"

	cases := []struct{ base, ref, want string }{
		{base: "", ref: "http://example.com/a/../b.yml", want: "http://example.com/b.yml"},
		{base: "file:///a/b.cwl", ref: ref + "#x", want: "file:///a/c.cwl#x"},
		{base: "/a/b.cwl", ref: ref, want: "file:///a/c.cwl"},
		{base: "", ref: "/a/c.cwl", want: "file:///a/c.cwl"},
	}

	for _, tc := range cases {
		got, err := f.Normalize(tc.base, tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("Normalize(%q, %q) = %q, %v, want %q", tc.base, tc.ref, got, err, tc.want)
		}
	}

	for _, tc := range []struct{ base, ref string }{{base: "", ref: ref}, {base: "rel/b.cwl", ref: ref}} {
		_, err := f.Normalize(tc.base, tc.ref)
		if !errors.Is(err, ErrFetchDenied) {
			t.Errorf("Normalize(%q, %q) = %v, want ErrFetchDenied: a relative path needs the working directory",
				tc.base, tc.ref, err)
		}
	}
}

// TestALoaderWithoutAFetcherFetchesNothing drives every fetch a salad Loader makes ($import, $include and
// a link check, plus the entry document) through a loader built with a nil fetcher, against a live server
// it must never contact.
func TestALoaderWithoutAFetcherFetchesNothing(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writeAll(t, w, "id: fetched\n")
	}))
	t.Cleanup(server.Close)

	loader := NewLoader(nil, WithContext(schemaContext(t, refFieldSchema)))

	cases := map[string]string{
		"$import":    "id: root\nopaque: {$import: " + server.URL + "/in.yml}\n",
		"$include":   "id: root\nopaque: {$include: " + server.URL + "/in.txt}\n",
		"link check": "id: root\nlink: " + server.URL + "/other.yml\n",
	}

	for name, body := range cases {
		_, err := loader.LoadNode(mustParse(t, testFile, body), "file:///base/doc.yml")
		if !errors.Is(err, ErrFetchDenied) {
			t.Errorf("%s: LoadNode = %v, want ErrFetchDenied", name, err)
		}
	}

	_, err := loader.Load(server.URL + "/doc.yml")
	if !errors.Is(err, ErrFetchDenied) {
		t.Errorf("Load = %v, want ErrFetchDenied", err)
	}

	if n := hits.Load(); n != 0 {
		t.Errorf("the server saw %d requests, want none", n)
	}

	doc, err := loader.LoadNode(mustParse(t, testFile, "id: root\nlink: \"#root\"\n"), "file:///base/doc.yml")
	if err != nil || doc == nil {
		t.Errorf("a self-contained document failed to load without a fetcher: %v", err)
	}
}

func TestErrorUnwrapsItsCause(t *testing.T) {
	t.Parallel()

	cause := errStubFetch
	leaf := Wrapf(SourceLine{}, cause, "cannot fetch %s", "x")
	tree := Group(SourceLine{}, "outer", leaf)

	if !errors.Is(tree, cause) {
		t.Error("a group does not answer errors.Is for a leaf's cause")
	}

	if leaf.Error() != "cannot fetch x" || !errors.Is(leaf.Cause, cause) {
		t.Errorf("Error() = %q, want the message alone", leaf.Error())
	}
}
