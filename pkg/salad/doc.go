// Package salad implements a generic Schema Salad engine: document loading,
// $import/$include resolution, schema flattening, and instance validation.
// CWL-agnostic; pkg/cwlcore builds the CWL v1.2 model on top of it.
//
// A [Loader] reads documents only through the [Fetcher] it is built with ([NewLoader]'s first argument);
// nothing in the package holds a fetcher of its own. [DenyFetcher] (also what a nil fetcher means) reads
// nothing, failing with [ErrFetchDenied]; [NewDefaultFetcher] reads file:// and http(s)://; [FSFetcher]
// serves an [io/fs.FS].
package salad
