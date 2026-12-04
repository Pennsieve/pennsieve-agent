package shared

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/download"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type noSubscribers struct{}

func (noSubscribers) GetSubscribers() sync.Map { return sync.Map{} }

// manifestServer serves a two-page manifest of three files, one blocked file
// and one file still being scanned. The first link to f2 has expired;
// signing it again works.
func manifestServer(t *testing.T) (*httptest.Server, *[]download.ManifestRequest) {
	var mu sync.Mutex
	var requests []download.ManifestRequest
	expired := true
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	file := func(id int64, name string, path []string, sig string) download.ManifestFile {
		return download.ManifestFile{
			NodeId: fmt.Sprintf("N:package:%d", id), FileId: id, FileName: name, Path: path,
			URL: fmt.Sprintf("%s/s3/%d?%s", srv.URL, id, sig), Size: 4,
		}
	}
	mux.HandleFunc("/downloads/manifests", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "N:dataset:1", r.URL.Query().Get("dataset_id"))
		var req download.ManifestRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		page := download.ManifestPage{Header: download.ManifestHeader{Count: 3, Size: 12, BlockedCount: 1, PendingCount: 1}}
		switch {
		case len(req.NodeIds) == 1 && req.NodeIds[0] == "N:package:2":
			page.Data = []download.ManifestFile{file(2, "b.csv", []string{"study"}, "fresh")}
		case req.Cursor == "":
			page.Data = []download.ManifestFile{file(1, "a.csv", []string{"study"}, "sig"), file(2, "b.csv", []string{"study"}, "old")}
			page.Blocked = []download.BlockedFile{{NodeId: "N:package:9", FileName: "virus.exe", ScanStatus: "infected"}}
			page.Next = "c1"
		case req.Cursor == "c1":
			page.Data = []download.ManifestFile{file(3, "c.csv", []string{"study", "sub"}, "sig")}
			page.Pending = []download.PendingFile{{NodeId: "N:package:8", FileName: "new.edf", ScanStatus: "scanning"}}
		}
		require.NoError(t, json.NewEncoder(w).Encode(page))
	})
	mux.HandleFunc("/s3/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.RawQuery == "old" && expired {
			expired = false
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, "data")
	})
	return srv, &requests
}

func testDownloader(srv *httptest.Server) downloader {
	client := pennsieve.NewClient(pennsieve.APIParams{ApiHost2: srv.URL})
	client.APISession = pennsieve.APISession{Token: "t", Expiration: time.Now().Add(time.Hour)}
	return NewDownloader(noSubscribers{}, client)
}

func TestDownloadManifest(t *testing.T) {
	srv, requests := manifestServer(t)
	defer srv.Close()
	d := testDownloader(srv)
	root := t.TempDir()

	var mu sync.Mutex
	var done []string
	res, err := d.DownloadManifest(context.Background(), ManifestDownload{
		DatasetId: "N:dataset:1",
		Target: func(f download.ManifestFile) string {
			return SafeJoin(root, append(f.Path, f.FileName)...)
		},
		Done: func(f download.ManifestFile, target string) {
			mu.Lock()
			defer mu.Unlock()
			done = append(done, f.FileName)
		},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, ManifestResult{Downloaded: 3, Blocked: 1, Pending: 1}, res)
	assert.ElementsMatch(t, []string{"a.csv", "b.csv", "c.csv"}, done)

	for _, p := range []string{"study/a.csv", "study/b.csv", "study/sub/c.csv"} {
		b, err := os.ReadFile(filepath.Join(root, p))
		if assert.NoError(t, err, p) {
			assert.Equal(t, "data", string(b))
		}
	}
	assert.NoFileExists(t, filepath.Join(root, "virus.exe"))
	assert.NoFileExists(t, filepath.Join(root, "new.edf"))

	require.Len(t, *requests, 3, "two pages, and the expired link signed again")
	var cursors []string
	for _, r := range *requests {
		if len(r.NodeIds) > 0 {
			assert.Equal(t, download.ManifestRequest{NodeIds: []string{"N:package:2"}}, r, "signed again by its package: a package is one file")
			continue
		}
		cursors = append(cursors, r.Cursor)
	}
	assert.Equal(t, []string{"", "c1"}, cursors)
}

func TestDownloadManifestContinuesFromAFirstPage(t *testing.T) {
	srv, requests := manifestServer(t)
	defer srv.Close()
	d := testDownloader(srv)
	root := t.TempDir()

	first := &download.ManifestPage{Next: "c1"}
	res, err := d.DownloadManifest(context.Background(), ManifestDownload{
		DatasetId: "N:dataset:1",
		Target: func(f download.ManifestFile) string {
			if f.FileId == 3 {
				return ""
			}
			return SafeJoin(root, f.FileName)
		},
	}, first)
	require.NoError(t, err)
	assert.Equal(t, ManifestResult{Skipped: 1, Pending: 1}, res, "c1 holds c.csv, skipped, and new.edf, still being scanned")
	require.Len(t, *requests, 1)
	assert.Equal(t, "c1", (*requests)[0].Cursor, "the first page isn't requested again")
}

// The manifest download-service sends while files are still being scanned:
// they have no link, and the header counts them across the selection.
const pendingManifestPage = `{
	"header": {"count": 1, "size": 4, "blockedCount": 0, "pendingCount": 2, "expiresAt": "2026-10-17T12:00:00Z"},
	"data": [{"nodeId": "N:package:1", "fileId": 1, "fileName": "a.csv", "packageName": "a", "path": [], "url": "https://s3/a", "size": 4}],
	"blocked": [],
	"pending": [
		{"nodeId": "N:package:7", "fileName": "new.edf", "packageName": "new", "scanStatus": "pending"},
		{"nodeId": "N:package:8", "fileName": "newer.edf", "packageName": "newer", "scanStatus": "scanning"}
	]
}`

func TestManifestPageDecodesPendingFiles(t *testing.T) {
	var page download.ManifestPage
	require.NoError(t, json.Unmarshal([]byte(pendingManifestPage), &page))
	assert.Equal(t, 2, page.Header.PendingCount)
	assert.Equal(t, []download.PendingFile{
		{NodeId: "N:package:7", FileName: "new.edf", PackageName: "new", ScanStatus: "pending"},
		{NodeId: "N:package:8", FileName: "newer.edf", PackageName: "newer", ScanStatus: "scanning"},
	}, page.Pending)

	var old download.ManifestPage
	require.NoError(t, json.Unmarshal([]byte(`{"header": {"count": 0}, "data": [], "blocked": []}`), &old),
		"a download-service without the scan wait gate sends no pending files")
	assert.Zero(t, old.Header.PendingCount)
	assert.Empty(t, old.Pending)
}

func TestDownloadManifestCountsPendingFiles(t *testing.T) {
	var first download.ManifestPage
	require.NoError(t, json.Unmarshal([]byte(pendingManifestPage), &first))
	d := NewDownloader(noSubscribers{}, pennsieve.NewClient(pennsieve.APIParams{}))

	// The only page is already here, so nothing is requested; the one file
	// with a link is skipped to keep the test offline.
	res, err := d.DownloadManifest(context.Background(), ManifestDownload{
		DatasetId: "N:dataset:1",
		Target:    func(download.ManifestFile) string { return "" },
	}, &first)
	require.NoError(t, err, "files still being scanned don't fail the download")
	assert.Equal(t, ManifestResult{Skipped: 1, Pending: 2}, res)
}

func TestSafeJoin(t *testing.T) {
	root := filepath.FromSlash("/data")
	assert.Equal(t, filepath.FromSlash("/data/study/a.csv"), SafeJoin(root, "study", "a.csv"))
	assert.Equal(t, filepath.FromSlash("/data/_/_/etc_passwd"), SafeJoin(root, "..", "", "etc/passwd"))
	assert.Equal(t, filepath.FromSlash("/data/a_b"), SafeJoin(root, `a\b`))
}

func TestDownloadManifestCancelledMidFile(t *testing.T) {
	shortTimeouts(t)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/downloads/manifests", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(download.ManifestPage{Data: []download.ManifestFile{{
			NodeId: "N:package:1", FileId: 1, FileName: "big.edf", URL: srv.URL + "/s3/1", Size: 1 << 30,
		}}}))
	})
	mux.HandleFunc("/s3/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "partial")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	root := t.TempDir()
	target := filepath.Join(root, "big.edf")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if b, err := os.ReadFile(target + PartSuffix); err == nil && len(b) > 0 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	d := testDownloader(srv)
	res, err := d.DownloadManifest(ctx, ManifestDownload{
		DatasetId: "N:dataset:1",
		Target:    func(download.ManifestFile) string { return target },
	}, nil)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, res.Failed)
	assert.NoFileExists(t, target, "a file the download didn't finish is removed")
	assert.NoFileExists(t, target+PartSuffix)
}

// shortTimeouts makes retries and hung servers fast for the test.
func shortTimeouts(t *testing.T) {
	oldRetry, oldResponse, oldStall, oldClient := retryWait, responseTimeout, stallTimeout, downloadClient
	retryWait, responseTimeout, stallTimeout = 10*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
	downloadClient = newDownloadClient()
	t.Cleanup(func() {
		retryWait, responseTimeout, stallTimeout = oldRetry, oldResponse, oldStall
		downloadClient.CloseIdleConnections()
		downloadClient = oldClient
	})
}

func startServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// manifestOf serves a one-page manifest of files of the given size, linked to
// s3, and returns a downloader for it.
func manifestOf(t *testing.T, s3 *httptest.Server, size int64, names ...string) downloader {
	var page download.ManifestPage
	for i, name := range names {
		page.Data = append(page.Data, download.ManifestFile{
			NodeId: fmt.Sprintf("N:package:%d", i), FileId: int64(i), FileName: name,
			URL: fmt.Sprintf("%s/s3/%d", s3.URL, i), Size: size,
		})
	}
	api := startServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(page))
	})
	return testDownloader(api)
}

func downloadInto(ctx context.Context, d downloader, root string, done func()) (ManifestResult, error) {
	return d.DownloadManifest(ctx, ManifestDownload{
		DatasetId: "N:dataset:1",
		Target:    func(f download.ManifestFile) string { return filepath.Join(root, f.FileName) },
		Done:      func(download.ManifestFile, string) { done() },
	}, nil)
}

func TestDownloadManifestRetries(t *testing.T) {
	shortTimeouts(t)
	tests := []struct {
		name           string
		status         int
		failures       int
		wantRequests   int32
		wantDownloaded int
	}{
		{"500 once, then ok", 500, 1, 2, 1},
		{"500 always", 500, 100, 5, 0},
		{"404 is final", 404, 100, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			s3 := startServer(t, func(w http.ResponseWriter, r *http.Request) {
				if int(requests.Add(1)) <= tt.failures {
					w.WriteHeader(tt.status)
					return
				}
				fmt.Fprint(w, "data")
			})
			res, err := downloadInto(context.Background(), manifestOf(t, s3, 4, "a.csv"), t.TempDir(), func() {})
			require.NoError(t, err)
			assert.Equal(t, tt.wantRequests, requests.Load())
			assert.Equal(t, tt.wantDownloaded, res.Downloaded)
			assert.Equal(t, 1-tt.wantDownloaded, res.Failed)
		})
	}
}

func TestDownloadManifestHungServer(t *testing.T) {
	shortTimeouts(t)
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"no response headers", func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
		{"body stops midway", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, "abc")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
		{"error body stops midway", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "abc")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The deadline only fires if the download hangs.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			res, err := downloadInto(ctx, manifestOf(t, startServer(t, tt.handler), 100, "a.csv"), root, func() {})
			require.NoError(t, err)
			assert.Equal(t, 1, res.Failed)
			assert.NoFileExists(t, filepath.Join(root, "a.csv"+PartSuffix))
		})
	}
}

func TestDownloadManifestReusesConnections(t *testing.T) {
	tests := []struct {
		name           string
		handler        http.HandlerFunc
		wantDownloaded int
		wantFailed     int
	}{
		{"ok", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "data")
		}, 200, 0},
		{"404 with a body", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>")
		}, 0, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var conns atomic.Int32
			s3 := httptest.NewUnstartedServer(tt.handler)
			s3.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					conns.Add(1)
				}
			}
			s3.Start()
			t.Cleanup(s3.Close)

			names := make([]string, 200)
			for i := range names {
				names[i] = fmt.Sprintf("f%d.csv", i)
			}
			res, err := downloadInto(context.Background(), manifestOf(t, s3, 4, names...), t.TempDir(), func() {})
			require.NoError(t, err)
			assert.Equal(t, tt.wantDownloaded, res.Downloaded)
			assert.Equal(t, tt.wantFailed, res.Failed)
			assert.LessOrEqual(t, conns.Load(), int32(10))
		})
	}
}

func TestDownloadManifestAlwaysDownload(t *testing.T) {
	s3 := startServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data")
	})
	root := t.TempDir()
	target := filepath.Join(root, "a.csv")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0644))

	var dones atomic.Int32
	d := manifestOf(t, s3, 4, "a.csv")
	res, err := d.DownloadManifest(context.Background(), ManifestDownload{
		DatasetId:      "N:dataset:1",
		Target:         func(f download.ManifestFile) string { return filepath.Join(root, f.FileName) },
		Done:           func(download.ManifestFile, string) { dones.Add(1) },
		AlwaysDownload: true,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Downloaded)
	assert.Equal(t, int32(1), dones.Load())
	b, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "data", string(b))
}

func TestDownloadManifestPanicCountsAsFailed(t *testing.T) {
	s3 := startServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data")
	})
	root := t.TempDir()
	d := manifestOf(t, s3, 4, "a.csv", "boom.csv", "c.csv")
	res, err := d.DownloadManifest(context.Background(), ManifestDownload{
		DatasetId: "N:dataset:1",
		Target: func(f download.ManifestFile) string {
			if f.FileName == "boom.csv" {
				panic("bad file")
			}
			return filepath.Join(root, f.FileName)
		},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Failed)
	assert.Equal(t, 2, res.Downloaded)
}

func TestDownloadManifestSkipsFilesAlreadyDownloaded(t *testing.T) {
	tests := []struct {
		name        string
		existing    string
		wantPresent int
		wantContent string
	}{
		{"same size is kept", "keep", 1, "keep"},
		{"other size is downloaded again", "xx", 0, "data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests, dones atomic.Int32
			s3 := startServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				fmt.Fprint(w, "data")
			})
			root := t.TempDir()
			target := filepath.Join(root, "a.csv")
			require.NoError(t, os.WriteFile(target, []byte(tt.existing), 0644))

			res, err := downloadInto(context.Background(), manifestOf(t, s3, 4, "a.csv"), root, func() { dones.Add(1) })
			require.NoError(t, err)
			assert.Equal(t, tt.wantPresent, res.Present)
			assert.Equal(t, 1-tt.wantPresent, res.Downloaded)
			assert.Equal(t, int32(1-tt.wantPresent), requests.Load())
			assert.Equal(t, int32(1-tt.wantPresent), dones.Load())
			b, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, tt.wantContent, string(b))
		})
	}
}

func TestDownloadManifestFailureKeepsExistingFile(t *testing.T) {
	shortTimeouts(t)
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"refused", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }},
		{"body cut short", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, "abc")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "a.csv")
			require.NoError(t, os.WriteFile(target, []byte("old"), 0644))

			res, err := downloadInto(context.Background(), manifestOf(t, startServer(t, tt.handler), 4, "a.csv"), root, func() {})
			require.NoError(t, err)
			assert.Equal(t, 1, res.Failed)
			b, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "old", string(b))
			assert.NoFileExists(t, target+PartSuffix)
		})
	}
}
