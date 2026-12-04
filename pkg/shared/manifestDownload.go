package shared

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/download"
	log "github.com/sirupsen/logrus"
)

// retryWait is the wait before the first retry; it doubles each time.
var retryWait = time.Second

const maxAttempts = 5

// PartSuffix marks an unfinished download.
const PartSuffix = ".pennsieve-part"

// MaxManifestNodeIds is the most nodeIds download-service takes in one
// manifest request.
const MaxManifestNodeIds = 1000

// ManifestDownload is a selection of a dataset to download through
// download-service.
type ManifestDownload struct {
	DatasetId string
	Request   download.ManifestRequest
	// Target is where a file is saved; "" skips it.
	Target func(f download.ManifestFile) string
	// Done, if set, is called after each file is saved, from the download
	// workers: it must be safe for concurrent use.
	Done func(f download.ManifestFile, target string)
	// Workers download a page's files in parallel (default 5).
	Workers int
	// AlwaysDownload is set by pull: its targets are placeholders, not earlier downloads.
	AlwaysDownload bool
}

// ManifestResult counts what a manifest download did.
type ManifestResult struct {
	Downloaded int
	Failed     int
	Skipped    int
	// Present files were skipped because they were already downloaded.
	Present int
	// Blocked files didn't pass the malware scan and aren't served.
	Blocked int
	// Pending files are still being scanned for malware: they aren't served
	// yet, and a later download gets them.
	Pending int
}

// DownloadManifest downloads every file of a selection. It asks
// download-service for one page of signed links at a time and downloads the
// page before asking for the next, so links are used soon after they're
// signed; one that expires anyway is signed again. first is the selection's
// first page when the caller already has it, else nil.
func (s *downloader) DownloadManifest(ctx context.Context, d ManifestDownload, first *download.ManifestPage) (ManifestResult, error) {
	var res ManifestResult
	handle := func(page *download.ManifestPage) error {
		for _, b := range page.Blocked {
			log.Warnf("Not downloading %s: it didn't pass the malware scan (%s)", b.FileName, b.ScanStatus)
		}
		res.Blocked += len(page.Blocked)
		for _, p := range page.Pending {
			log.Warnf("Not downloading %s yet: it is still being scanned for malware (%s)", p.FileName, p.ScanStatus)
		}
		res.Pending += len(page.Pending)
		s.downloadPage(ctx, d, page.Data, &res)
		return ctx.Err()
	}

	req := d.Request
	if first != nil {
		if err := handle(first); err != nil || first.Next == "" {
			return res, err
		}
		req.Cursor = first.Next
	}
	err := s.pennsieveClient.Download.WalkManifest(ctx, d.DatasetId, req, handle)
	return res, err
}

func (s *downloader) downloadPage(ctx context.Context, d ManifestDownload, files []download.ManifestFile, res *ManifestResult) {
	var mu sync.Mutex
	panicked := inParallel(ctx, d.Workers, files, func(f download.ManifestFile) {
		target := d.Target(f)
		if target == "" {
			mu.Lock()
			res.Skipped++
			mu.Unlock()
			return
		}
		size := f.Size
		if d.AlwaysDownload {
			size = -1 // matches no file, so the present check never skips
		}
		present, err := downloadTo(ctx, target, size, func(path string) error {
			return s.downloadOrResign(ctx, d.DatasetId, f, path)
		})
		if err == nil && !present && d.Done != nil {
			d.Done(f, target)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil:
			log.Errorf("Download of %s failed: %v", target, err)
			res.Failed++
		case present:
			res.Present++
		default:
			res.Downloaded++
		}
	})
	res.Failed += panicked
}

// inParallel runs fn on items with workers goroutines (default 5), and
// stops handing out items once ctx is done. It returns how many items
// panicked.
func inParallel[T any](ctx context.Context, workers int, items []T, fn func(T)) int {
	if workers <= 0 {
		workers = 5
	}
	jobs := make(chan T)
	var wg sync.WaitGroup
	var panicked atomic.Int32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if runSafely(fn, item) {
					panicked.Add(1)
				}
			}
		}()
	}
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		jobs <- item
	}
	close(jobs)
	wg.Wait()
	return int(panicked.Load())
}

// runSafely runs fn so one panicking file doesn't stop the whole download.
func runSafely[T any](fn func(T), item T) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("Download worker panicked: %v", r)
			panicked = true
		}
	}()
	fn(item)
	return false
}

// downloadTo downloads into target through a temp file, retrying
// failures, so target only ever holds a whole file. A target that already
// has the expected size is left alone (present).
func downloadTo(ctx context.Context, target string, size int64, fetch func(path string) error) (bool, error) {
	if info, err := os.Stat(target); err == nil && !info.IsDir() && info.Size() == size {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), os.ModePerm); err != nil {
		return false, err
	}

	part := target + PartSuffix
	defer os.Remove(part)
	wait := retryWait
	for attempt := 1; ; attempt++ {
		err := fetch(part)
		if err == nil {
			return false, os.Rename(part, target)
		}
		if attempt == maxAttempts || !retryable(ctx, err) {
			return false, err
		}
		log.Warnf("Download of %s failed (attempt %d), retrying: %v", target, attempt, err)
		if err := sleep(ctx, wait); err != nil {
			return false, err
		}
		wait *= 2
	}
}

// retryable is false when the caller cancelled, a local file failed (such as
// a full disk), or the server refused the request in a way asking again won't
// change.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.As(err, new(*fs.PathError)) {
		return false
	}
	var status *StatusError
	var httpErr *pennsieve.HTTPError
	code := 0
	switch {
	case errors.As(err, &status):
		code = status.StatusCode
	case errors.As(err, &httpErr):
		code = httpErr.StatusCode
	}
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests {
		return true
	}
	return code < 400 || code >= 500
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *downloader) downloadOrResign(ctx context.Context, datasetId string, f download.ManifestFile, path string) error {
	_, err := s.DownloadFileFromPresignedUrl(ctx, f.URL, path, f.NodeId)
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusForbidden {
		return err
	}

	// The link expired before its turn: sign this file again. A package is
	// one file, so its node id is enough.
	page, err := s.pennsieveClient.Download.GetManifestPage(ctx, datasetId, download.ManifestRequest{
		NodeIds: []string{f.NodeId},
	})
	if err != nil {
		return err
	}
	for _, again := range page.Data {
		if again.NodeId == f.NodeId {
			_, err = s.DownloadFileFromPresignedUrl(ctx, again.URL, path, f.NodeId)
			return err
		}
	}
	return fmt.Errorf("%s is no longer in the dataset", f.FileName)
}

// SafeJoin joins names from the platform onto root, keeping the result
// inside root: a name can't climb out with "..", or add folders with a
// separator.
func SafeJoin(root string, names ...string) string {
	parts := []string{root}
	for _, n := range names {
		n = strings.NewReplacer("/", "_", "\\", "_").Replace(n)
		if n == "" || n == "." || n == ".." {
			n = "_"
		}
		parts = append(parts, n)
	}
	return filepath.Join(parts...)
}
