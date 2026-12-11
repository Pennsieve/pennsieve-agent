package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/zarrasset/zarrassettest"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/timeseries"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/pennsieve/timeseries-zarr-go/store"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Fixture bundles, relative to pkg/server.
const (
	zarrSampleDir = "../../resources/test/tszarr/sample.zarr"
	zarrEventsDir = "../../resources/test/tszarr/events_all_columns"
	zarrRunsDir   = "../../resources/test/tszarr/continuous_runs"
)

const (
	// zarrDatasetID is the dataset that every test package belongs to.
	zarrDatasetID = "N:dataset:zarr"
	// zarrCreatedAt is the created_at of the assets that MapPackage makes.
	zarrCreatedAt = "2026-01-01T00:00:00Z"
)

// zarrEnv is a fake Pennsieve for the timeseries gRPC tests. One httptest
// mux, whose URL is both API hosts of Client, serves
//
//   - GET /packages/assets, the viewer assets of a package, with the
//     CloudFront signing block,
//   - GET /packages/assets/{id}, one asset with fresh signing (the signer
//     of the bundle store calls it), and
//   - GET /timeseries/package/{id}/channels and .../range, the legacy
//     time series API. Every request is recorded.
//
// The bundles are served by zarrassettest, one server per mapped
// package, which checks the signing of every request. The asset list says
// which package has which asset and where its bundle is.
//
// Build one with newZarrEnv, or with (*GRPCTestSuite).useZarrEnv, which
// also injects Client into the test server and isolates the home
// directory. To serve a package, call MapPackage with a bundle directory
// (any of the zarr*Dir fixtures); to give it other assets, such as a
// non-zarr one, call SetAssets. To add a route, register it on Mux; the
// existing routes have setters. The helper is meant to grow: the range
// and event tests extend it.
type zarrEnv struct {
	t *testing.T
	// Mux is the mux of the fake. Tests can add routes before the first
	// request.
	Mux *http.ServeMux
	// URL is the base URL of the fake.
	URL string
	// Client is a Pennsieve client that sends every request to the fake.
	Client *pennsieve.Client

	mu             sync.Mutex
	assets         map[string][]viewerassets.ViewerAsset
	bundles        map[string]*zarrassettest.Server
	legacyChannels map[string][]timeseries.GetChannelsResponse
	listStatus     int
	listCalls      int
	getCalls       int
	legacyHits     []legacyHit
}

// legacyHit is a request that reached the legacy time series routes.
type legacyHit struct {
	// Route is "channels" or "range".
	Route     string
	PackageID string
	Query     url.Values
}

func newZarrEnv(t *testing.T) *zarrEnv {
	t.Helper()
	e := &zarrEnv{
		t:              t,
		Mux:            http.NewServeMux(),
		assets:         map[string][]viewerassets.ViewerAsset{},
		bundles:        map[string]*zarrassettest.Server{},
		legacyChannels: map[string][]timeseries.GetChannelsResponse{},
	}
	srv := httptest.NewServer(e.Mux)
	t.Cleanup(srv.Close)
	e.URL = srv.URL

	e.Mux.HandleFunc("/packages/assets", e.handleList)
	e.Mux.HandleFunc("/packages/assets/", e.handleGet)
	e.Mux.HandleFunc("/timeseries/package/", e.handleLegacy)

	// Both hosts point at the fake. The profile client would send the
	// API2 requests to the real host (pkg/config/hosts.go).
	e.Client = pennsieve.NewClient(pennsieve.APIParams{
		ApiHost: srv.URL, ApiHost2: srv.URL,
	})
	e.Client.APISession = pennsieve.APISession{
		Token: "t", Expiration: time.Now().Add(time.Hour),
	}
	return e
}

// signing returns the signing block of the fake. It is valid for a day of
// real time, because the signer of the bundle store uses the real clock.
func (e *zarrEnv) signing() *viewerassets.CloudFrontSigning {
	return &viewerassets.CloudFrontSigning{
		Policy: "p", Signature: "s", KeyPairID: "k",
		PolicyInfo: &viewerassets.PolicyInfo{
			ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		},
	}
}

// MapPackage makes the package's only asset a ready timeseries-zarr asset
// whose bundle is the directory dir, and returns the server of the bundle,
// whose request counts a test can read. The asset id is "asset-" and the
// package id.
func (e *zarrEnv) MapPackage(pkg, dir string) *zarrassettest.Server {
	e.t.Helper()
	srv := zarrassettest.New(e.t, dir)
	srv.SetAuth("p", "s", "k")
	id := "asset-" + pkg
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bundles[id] = srv
	e.assets[pkg] = []viewerassets.ViewerAsset{{
		ID:         id,
		DatasetID:  zarrDatasetID,
		Name:       "viewer",
		AssetType:  viewerassets.AssetTypeTimeseriesZarr,
		AssetURL:   srv.URL,
		Status:     viewerassets.StatusReady,
		PackageIDs: []string{pkg},
		CreatedAt:  zarrCreatedAt,
	}}
	return srv
}

// SetAssets replaces the asset list of the package. No argument makes the
// package have no assets.
func (e *zarrEnv) SetAssets(pkg string, assets ...viewerassets.ViewerAsset) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.assets[pkg] = assets
}

// SetLegacyChannels sets the answer of the legacy channels route.
func (e *zarrEnv) SetLegacyChannels(pkg string,
	channels ...timeseries.GetChannelsResponse) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.legacyChannels[pkg] = channels
}

// SetListStatus makes the asset list answer with the HTTP status code and
// no assets. 0 restores the normal answer.
func (e *zarrEnv) SetListStatus(code int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listStatus = code
}

// Bundle returns the server of the bundle of an asset, or nil.
func (e *zarrEnv) Bundle(assetID string) *zarrassettest.Server {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bundles[assetID]
}

// ListCalls returns how many requests for the asset list have arrived.
func (e *zarrEnv) ListCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.listCalls
}

// GetCalls returns how many requests for a single asset have arrived.
func (e *zarrEnv) GetCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.getCalls
}

// LegacyHits returns the requests that reached the legacy routes, oldest
// first. route is "channels" or "range"; "" returns all of them.
func (e *zarrEnv) LegacyHits(route string) []legacyHit {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []legacyHit
	for _, h := range e.legacyHits {
		if route == "" || h.Route == route {
			out = append(out, h)
		}
	}
	return out
}

func (e *zarrEnv) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	require.NoError(e.t, json.NewEncoder(w).Encode(v))
}

func (e *zarrEnv) handleList(w http.ResponseWriter, r *http.Request) {
	pkg := r.URL.Query().Get("package_id")
	e.mu.Lock()
	e.listCalls++
	assets := append([]viewerassets.ViewerAsset{}, e.assets[pkg]...)
	code := e.listStatus
	e.mu.Unlock()
	if code != 0 {
		http.Error(w, `{"message":"failed"}`, code)
		return
	}
	e.writeJSON(w, viewerassets.ListViewerAssetsResponse{
		Assets: assets, CloudFront: e.signing(),
	})
}

func (e *zarrEnv) handleGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/packages/assets/")
	e.mu.Lock()
	e.getCalls++
	var found *viewerassets.ViewerAsset
	for _, list := range e.assets {
		for i := range list {
			if list[i].ID == id {
				found = &list[i]
			}
		}
	}
	e.mu.Unlock()
	if found == nil {
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		return
	}
	e.writeJSON(w, viewerassets.GetViewerAssetResponse{
		Asset: *found, CloudFront: e.signing(),
	})
}

// handleLegacy serves /timeseries/package/{id}/channels and /range. The
// range answer holds no channels: a test that needs blocks adds its own
// route to Mux before the first request.
func (e *zarrEnv) handleLegacy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/timeseries/package/")
	pkg, route, ok := strings.Cut(rest, "/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	e.mu.Lock()
	e.legacyHits = append(e.legacyHits, legacyHit{
		Route: route, PackageID: pkg, Query: r.URL.Query(),
	})
	channels := e.legacyChannels[pkg]
	e.mu.Unlock()

	switch route {
	case "channels":
		if channels == nil {
			channels = []timeseries.GetChannelsResponse{}
		}
		e.writeJSON(w, channels)
	case "range":
		e.writeJSON(w, timeseries.GetRangeResponse{})
	default:
		http.NotFound(w, r)
	}
}

// useZarrEnv starts a fake Pennsieve, gives the test server a client for it,
// and points the home directory at a temp dir. It must run before the first
// call that creates a service of the test server. The legacy channel cache
// of the shared test database is emptied before and after the test.
func (s *GRPCTestSuite) useZarrEnv() *zarrEnv {
	s.useTempHome()
	env := newZarrEnv(s.T())
	s.Require().Nil(s.testServer.client,
		"a service already built its client")
	s.testServer.client = env.Client

	clear := func() {
		_, err := s.db.Exec("DELETE FROM ts_channel")
		s.NoError(err)
	}
	clear()
	s.T().Cleanup(clear)
	return env
}

// localBundle opens a fixture bundle straight from disk, so that a test
// can compute what the library returns.
func localBundle(t *testing.T, dir string) (*tszarr.Bundle, int64) {
	t.Helper()
	b, err := tszarr.Open(context.Background(), store.NewFileStore(dir),
		nil)
	require.NoError(t, err)
	var ref int64
	if rec, ok := b.Recording(); ok && !rec.ReferenceTime.IsZero() {
		ref = rec.ReferenceTime.UnixMicro()
	}
	return b, ref
}

// legacyChannelsFor returns the legacy channel list of two channels.
func legacyChannelsFor() []timeseries.GetChannelsResponse {
	return []timeseries.GetChannelsResponse{
		{ChannelID: "N:channel:1", Name: "L1", StartTime: 1_000_000,
			EndTime: 9_000_000, Unit: "uV", Rate: 256.5},
		{ChannelID: "N:channel:2", Name: "L2", StartTime: 2_000_000,
			EndTime: 8_000_000, Unit: "mV", Rate: 1000},
	}
}

func (s *GRPCTestSuite) channels(pkg string, includeEvents, refresh bool,
) (*api.GetTimeseriesChannelsResponse, error) {
	return s.grpcClient.GetTimeseriesChannels(s.ctx,
		&api.GetTimeseriesChannelsRequest{
			DatasetId: zarrDatasetID, PackageId: pkg,
			IncludeEvents: includeEvents, Refresh: refresh,
		})
}

func (s *GRPCTestSuite) requireCode(err error, code codes.Code,
) *status.Status {
	s.T().Helper()
	st, ok := status.FromError(err)
	s.Require().True(ok, "not a gRPC status: %v", err)
	s.Require().Equal(code, st.Code(), st.Message())
	return st
}

func (s *GRPCTestSuite) TestChannelsZarrSample() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:z1", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)
	s.Equal(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro(), ref)

	resp, err := s.channels("N:package:z1", false, false)
	s.Require().NoError(err)

	s.Equal("timeseries-zarr", resp.Source)
	s.Require().Len(resp.Channel, 4, "events are not listed by default")
	wantIDs := []string{"sineA", "sineB", "noise", "pausedA"}
	for i, c := range b.Continuous() {
		end, err := c.EndUs(s.ctx)
		s.Require().NoError(err)
		got := resp.Channel[i]
		s.Equal(wantIDs[i], got.Id)
		s.Equal(c.Name, got.Name)
		s.Equal(c.Unit, got.Unit)
		s.Equal("continuous", got.Kind)
		s.Equal(c.RateHz, got.RateHz)
		s.Equal(float32(c.RateHz), got.Rate)
		s.Equal(uint64(ref+c.OffsetUs), got.StartTime)
		s.Equal(uint64(ref+end), got.EndTime)
	}
	// Sine B starts 2 s into the recording.
	s.Equal(uint64(ref+2_000_000), resp.Channel[1].StartTime)
}

func (s *GRPCTestSuite) TestChannelsZarrIncludeEvents() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:z1", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)

	resp, err := s.channels("N:package:z1", true, false)
	s.Require().NoError(err)

	s.Equal("timeseries-zarr", resp.Source)
	s.Require().Len(resp.Channel, 6)
	for i, c := range b.Events() {
		got := resp.Channel[4+i]
		s.Equal([]string{"unitA", "marks"}[i], got.Id)
		s.Equal(c.Info().Index, 4+i)
		s.Equal(c.Name, got.Name)
		s.Equal("event", got.Kind)
		s.Zero(got.Rate)
		s.Zero(got.RateHz)
		s.Require().Positive(c.NumEvents)
		first, last, err := c.TimeRangeUs(s.ctx)
		s.Require().NoError(err)
		s.Equal(uint64(ref+first), got.StartTime)
		s.Equal(uint64(ref+last), got.EndTime)
	}
	for _, c := range resp.Channel[:4] {
		s.Equal("continuous", c.Kind)
	}
}

func (s *GRPCTestSuite) TestChannelsZarrEventsBundle() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:z2", zarrEventsDir)

	resp, err := s.channels("N:package:z2", true, false)
	s.Require().NoError(err)

	s.Require().Len(resp.Channel, 10)
	ref := time.Date(2024, 3, 14, 14, 15, 0, 0, time.UTC).UnixMicro()
	s.Equal("raw-0", resp.Channel[0].Id)
	s.Equal(uint64(ref), resp.Channel[0].StartTime)
	s.Equal(uint64(ref+64_000), resp.Channel[0].EndTime)
	s.Equal("events", resp.Channel[9].Id)
	s.Equal("event", resp.Channel[9].Kind)
}

func (s *GRPCTestSuite) TestChannelsLegacyWhenNoAsset() {
	env := s.useZarrEnv()
	env.SetAssets("N:package:l1")
	env.SetLegacyChannels("N:package:l1", legacyChannelsFor()...)

	resp, err := s.channels("N:package:l1", true, false)
	s.Require().NoError(err)

	s.Equal("timeseries", resp.Source)
	s.Require().Len(resp.Channel, 2)
	c := resp.Channel[0]
	s.Equal("N:channel:1", c.Id)
	s.Equal("L1", c.Name)
	s.Equal(uint64(1_000_000), c.StartTime)
	s.Equal(uint64(9_000_000), c.EndTime)
	s.Equal("uV", c.Unit)
	s.Equal(float32(256.5), c.Rate)
	s.Equal(256.5, c.RateHz)
	s.Equal("continuous", c.Kind)
	s.Equal(1000.0, resp.Channel[1].RateHz)

	hits := env.LegacyHits("channels")
	s.Require().Len(hits, 1)
	s.Equal("N:package:l1", hits[0].PackageID)
	s.Equal(zarrDatasetID, hits[0].Query.Get("dataset_id"))
}

func (s *GRPCTestSuite) TestChannelsLegacyWhenAssetIsNotZarr() {
	env := s.useZarrEnv()
	figure := viewerassets.ViewerAsset{
		ID: "fig-1", DatasetID: zarrDatasetID, AssetType: "figure",
		AssetURL: env.URL + "/fig", Status: viewerassets.StatusReady,
		CreatedAt: zarrCreatedAt,
	}
	notReady := viewerassets.ViewerAsset{
		ID: "zarr-1", DatasetID: zarrDatasetID,
		AssetType: viewerassets.AssetTypeTimeseriesZarr,
		AssetURL:  env.URL + "/z", Status: viewerassets.StatusCreated,
		CreatedAt: zarrCreatedAt,
	}
	env.SetAssets("N:package:l2", figure, notReady)
	env.SetLegacyChannels("N:package:l2", legacyChannelsFor()...)

	resp, err := s.channels("N:package:l2", false, false)
	s.Require().NoError(err)

	s.Equal("timeseries", resp.Source)
	s.Len(resp.Channel, 2)
	s.Len(env.LegacyHits("channels"), 1)
}

func (s *GRPCTestSuite) TestChannelsRefreshSkipsMemo() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:r1", zarrSampleDir)
	env.SetLegacyChannels("N:package:r1", legacyChannelsFor()...)

	resp, err := s.channels("N:package:r1", false, false)
	s.Require().NoError(err)
	s.Equal("timeseries-zarr", resp.Source)
	s.Equal(1, env.ListCalls())

	// The asset goes away. The memo still serves the zarr asset.
	env.SetAssets("N:package:r1")
	resp, err = s.channels("N:package:r1", false, false)
	s.Require().NoError(err)
	s.Equal("timeseries-zarr", resp.Source)
	s.Equal(1, env.ListCalls(), "the second call is served by the memo")
	s.Empty(env.LegacyHits(""))

	// refresh asks the service again and finds the package legacy.
	resp, err = s.channels("N:package:r1", false, true)
	s.Require().NoError(err)
	s.Equal("timeseries", resp.Source)
	s.Equal(2, env.ListCalls())
	s.Len(env.LegacyHits("channels"), 1)
}

func (s *GRPCTestSuite) TestChannelsZarrFailureDoesNotFallBack() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:f1", zarrSampleDir)
	env.SetLegacyChannels("N:package:f1", legacyChannelsFor()...)
	env.Bundle("asset-N:package:f1").SetForbidden("zarr.json", true)

	resp, err := s.channels("N:package:f1", false, false)

	s.Nil(resp)
	st := s.requireCode(err, codes.Unavailable)
	s.Contains(st.Message(), "asset-N:package:f1")
	s.Empty(env.LegacyHits(""), "a zarr asset never falls back")
}

func (s *GRPCTestSuite) TestChannelsAssetListFailureIsLegacy() {
	env := s.useZarrEnv()
	env.SetListStatus(http.StatusServiceUnavailable)
	env.SetLegacyChannels("N:package:l3", legacyChannelsFor()...)

	resp, err := s.channels("N:package:l3", false, false)
	s.Require().NoError(err)
	s.Equal("timeseries", resp.Source)
}
