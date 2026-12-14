package salad

import "testing"

// stubFetcher is a Fetcher that serves nothing; it exists so the option
// constructors can be exercised without a real fetcher.
type stubFetcher struct{}

var _ Fetcher = stubFetcher{}

func (stubFetcher) FetchText(string) ([]byte, error)        { return nil, nil }
func (stubFetcher) Exists(string) (bool, error)             { return false, nil }
func (stubFetcher) Normalize(_, ref string) (string, error) { return ref, nil }

func TestLoaderOptions(t *testing.T) {
	t.Parallel()

	var cfg loaderConfig
	for _, opt := range []LoaderOption{
		WithBaseURL("file:///workspace/"),
		WithSkipLinkCheck(true),
	} {
		opt(&cfg)
	}

	if cfg.baseURL != "file:///workspace/" {
		t.Errorf("baseURL = %q, want the configured value", cfg.baseURL)
	}

	if !cfg.skipLinkCheck {
		t.Error("WithSkipLinkCheck did not set the flag")
	}
}

func TestNewLoaderAppliesOptions(t *testing.T) {
	t.Parallel()

	l := NewLoader(nil, WithBaseURL("file:///a/"), WithSkipLinkCheck(true))
	if l.cfg.baseURL != "file:///a/" || !l.cfg.skipLinkCheck {
		t.Errorf("NewLoader did not apply its options: %+v", l.cfg)
	}

	if _, denied := NewLoader(nil).Fetcher().(denyFetcher); !denied {
		t.Error("a loader built with a nil fetcher should deny every fetch")
	}

	fetcher := stubFetcher{}
	if NewLoader(fetcher).Fetcher() != Fetcher(fetcher) {
		t.Error("NewLoader did not keep the fetcher it was given")
	}
}

func TestValidateOptions(t *testing.T) {
	t.Parallel()

	var cfg validateConfig
	if cfg.strict || cfg.strictForeign {
		t.Fatal("the zero validateConfig should be permissive")
	}

	Strict(true)(&cfg)
	StrictForeign(true)(&cfg)

	if !cfg.strict || !cfg.strictForeign {
		t.Errorf("options did not apply: %+v", cfg)
	}

	Strict(false)(&cfg)

	if cfg.strict {
		t.Error("Strict(false) did not clear the flag")
	}
}
