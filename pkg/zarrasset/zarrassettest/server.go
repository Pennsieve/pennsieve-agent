// Package zarrassettest serves a timeseries-zarr bundle directory over
// HTTP the way CloudFront serves a viewer asset, for tests.
//
// The server answers a request only when its query holds the Policy,
// Signature, and Key-Pair-Id values that the test has set. A wrong
// signature and an absent file both get 403, as they do from CloudFront
// without ListBucket permission. Range and suffix-range (Range: bytes=-N)
// requests are served by http.ServeContent.
//
//	srv := zarrassettest.New(t, "path/to/bundle.zarr")
//	srv.SetAuth("policy", "signature", "key-pair-id")
//	st := zarrasset.NewStore(srv.URL, t.TempDir(), signer, nil)
//	...
//	srv.Requests("0/raw/c/0") // requests that reached that object
package zarrassettest

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// prefix is the path below which the bundle is served, so that tests also
// cover an asset URL with a path.
const prefix = "/O1/D1/asset"

// Server serves one bundle directory. Its methods are safe for concurrent
// use.
type Server struct {
	// URL is the asset URL of the bundle, without a trailing slash and
	// without a query.
	URL string

	dir string
	srv *httptest.Server

	mu        sync.Mutex
	policy    string
	signature string
	keyPairID string
	counts    map[string]int
	forbidden map[string]bool
}

// New starts a server for the files below dir. The test closes it when it
// ends. Until SetAuth is called, the required values are all empty.
func New(t testing.TB, dir string) *Server {
	t.Helper()
	s := &Server{
		dir:       dir,
		counts:    map[string]int{},
		forbidden: map[string]bool{},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	s.URL = s.srv.URL + prefix
	return s
}

// SetAuth sets the query values that a request must carry. Calling it
// again rotates the signature: requests that carry the old values then
// get 403.
func (s *Server) SetAuth(policy, signature, keyPairID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy, s.signature, s.keyPairID = policy, signature, keyPairID
}

// SetForbidden makes the server answer 403 for the object at key, a
// slash-separated path below the bundle root such as "zarr.json", whether
// or not the file exists and whatever the signature. on false lifts it.
func (s *Server) SetForbidden(key string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.forbidden[key] = true
	} else {
		delete(s.forbidden, key)
	}
}

// Requests returns how many requests for key have arrived since the start
// or the last ResetCounts, whatever the answer was.
func (s *Server) Requests(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[key]
}

// TotalRequests returns how many requests for any object have arrived
// since the start or the last ResetCounts.
func (s *Server) TotalRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.counts {
		n += c
	}
	return n
}

// ResetCounts sets every request count to zero.
func (s *Server) ResetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts = map[string]int{}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.URL.Path, prefix+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}

	s.mu.Lock()
	s.counts[key]++
	q := r.URL.Query()
	authorized := q.Get("Policy") == s.policy &&
		q.Get("Signature") == s.signature &&
		q.Get("Key-Pair-Id") == s.keyPairID
	forced := s.forbidden[key]
	s.mu.Unlock()

	if !authorized || forced || key != path.Clean(key) ||
		strings.HasPrefix(key, "../") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(filepath.Join(s.dir, filepath.FromSlash(key)))
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.IsDir() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	http.ServeContent(w, r, path.Base(key), time.Time{}, f)
}
