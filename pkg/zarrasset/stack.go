package zarrasset

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/pennsieve/timeseries-zarr-go/store"
	log "github.com/sirupsen/logrus"
)

// fetchRetries is the number of extra attempts the HTTP store makes after a
// network error or a 5xx answer.
const fetchRetries = 3

// NewStore returns the store that a timeseries-zarr reader opens for an
// asset: forbiddenAsMissing over a disk cache in cacheDir over an HTTP
// store at assetURL, signed by s. client sends the requests, and nil means
// http.DefaultClient. Every request is logged at debug level with its
// method, path, and status, never with its query, so a signature does not
// reach the log.
func NewStore(assetURL, cacheDir string, s *Signer, client *http.Client,
) store.Store {
	if client == nil {
		client = http.DefaultClient
	}
	logged := *client
	logged.Transport = &loggingTransport{base: client.Transport}

	opts := &store.HTTPOptions{Client: &logged, Retries: fetchRetries}
	if s != nil {
		opts.Query = s.Query
		opts.OnForbidden = s.OnForbidden
	}
	remote := store.NewHTTPStore(strings.TrimRight(assetURL, "/"), opts)
	return newForbiddenAsMissing(store.NewDiskCache(remote, cacheDir))
}

// CacheDir returns the directory below root that caches the asset. It
// rejects an asset id that is empty, is "." or "..", or holds a slash or a
// backslash, so that an id cannot name a place outside root.
func CacheDir(root, assetID string) (string, error) {
	if assetID == "" || assetID == "." || assetID == ".." ||
		strings.ContainsAny(assetID, `/\`) {
		return "", fmt.Errorf("invalid asset id %q", assetID)
	}
	return filepath.Join(root, assetID), nil
}

// loggingTransport logs each request at debug level.
type loggingTransport struct {
	base http.RoundTripper
}

func (t *loggingTransport) RoundTrip(req *http.Request,
) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		// Log the cause only: a *url.Error holds the whole URL, query
		// included.
		cause := err
		var uerr *url.Error
		if errors.As(err, &uerr) {
			cause = uerr.Err
		}
		log.Debugf("zarr %s %s: %v", req.Method, req.URL.Path, cause)
		return nil, err
	}
	log.Debugf("zarr %s %s: %d", req.Method, req.URL.Path, resp.StatusCode)
	return resp, nil
}
