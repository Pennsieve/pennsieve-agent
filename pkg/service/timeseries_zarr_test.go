package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pennsieve/pennsieve-agent/v2/pkg/store"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/zarrasset/zarrassettest"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const zarrSampleDir = "../../resources/test/tszarr/sample.zarr"

var zarrT0 = time.Unix(1_800_000_000, 0)

// zarrClock is a settable clock.
type zarrClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *zarrClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *zarrClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakePackages embeds the interface and answers the two viewer asset
// calls, counting them.
type fakePackages struct {
	pennsieve.PackageService

	mu        sync.Mutex
	list      *viewerassets.ListViewerAssetsResponse
	listErr   error
	listCalls int
	getCalls  int
}

func (f *fakePackages) GetViewerAssets(_ context.Context, _, _ string,
) (*viewerassets.ListViewerAssetsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return f.list, f.listErr
}

func (f *fakePackages) GetViewerAsset(_ context.Context, _, assetID string,
) (*viewerassets.GetViewerAssetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	return nil, errors.New("unexpected GetViewerAsset " + assetID)
}

func (f *fakePackages) ListCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func (f *fakePackages) set(list *viewerassets.ListViewerAssetsResponse,
	err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.listErr = list, err
}

// fakeZarrStore is an in-memory store.TimeseriesZarrStore.
type fakeZarrStore struct {
	mu   sync.Mutex
	rows map[string]store.ZarrAssetRow
}

func newFakeZarrStore() *fakeZarrStore {
	return &fakeZarrStore{rows: map[string]store.ZarrAssetRow{}}
}

func (f *fakeZarrStore) UpsertAsset(_ context.Context,
	row store.ZarrAssetRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[row.AssetID] = row
	return nil
}

func (f *fakeZarrStore) AssetsForPackage(_ context.Context, pkg string,
) ([]store.ZarrAssetRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ZarrAssetRow
	for _, r := range f.rows {
		if r.PackageID == pkg {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeZarrStore) AllAssets(_ context.Context,
) ([]store.ZarrAssetRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ZarrAssetRow
	for _, r := range f.rows {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeZarrStore) DeleteAsset(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, id)
	return nil
}

func (f *fakeZarrStore) row(id string) (store.ZarrAssetRow, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	return r, ok
}

// zarrFixture bundles a service with its fakes.
type zarrFixture struct {
	svc   *timeseriesZarrService
	pkgs  *fakePackages
	store *fakeZarrStore
	clock *zarrClock
	root  string
}

func newZarrFixture(t *testing.T) *zarrFixture {
	t.Helper()
	f := &zarrFixture{
		pkgs:  &fakePackages{},
		store: newFakeZarrStore(),
		clock: &zarrClock{t: zarrT0},
		root:  filepath.Join(t.TempDir(), "timeseries-zarr"),
	}
	f.svc = newTimeseriesZarrService(f.store, f.pkgs, f.root, f.clock.Now)
	return f
}

// signing returns a signing that expires after d from the fixture clock.
// The policy does not decode, so the expiry comes from PolicyInfo.
func (f *zarrFixture) signing(d time.Duration,
) *viewerassets.CloudFrontSigning {
	return &viewerassets.CloudFrontSigning{
		Policy:    "p",
		Signature: "s",
		KeyPairID: "k",
		PolicyInfo: &viewerassets.PolicyInfo{
			ExpiresAt: f.clock.Now().Add(d).Unix(),
		},
	}
}

func readyAsset(id, url, created string) viewerassets.ViewerAsset {
	return viewerassets.ViewerAsset{
		ID:        id,
		AssetType: viewerassets.AssetTypeTimeseriesZarr,
		Status:    viewerassets.StatusReady,
		AssetURL:  url,
		CreatedAt: created,
	}
}

func listOf(sg *viewerassets.CloudFrontSigning,
	assets ...viewerassets.ViewerAsset) *viewerassets.ListViewerAssetsResponse {
	return &viewerassets.ListViewerAssetsResponse{
		Assets: assets, CloudFront: sg,
	}
}

func TestZarrResolve_Selection(t *testing.T) {
	f := newZarrFixture(t)
	wrongType := readyAsset("a1", "https://x/a1", "c1")
	wrongType.AssetType = "figure"
	created := readyAsset("a2", "https://x/a2", "c2")
	created.Status = viewerassets.StatusCreated
	noURL := readyAsset("a3", "", "c3")
	first := readyAsset("a4", "https://x/a4", "c4")
	second := readyAsset("a5", "https://x/a5", "c5")
	sg := f.signing(time.Hour)
	f.pkgs.set(listOf(sg, wrongType, created, noURL, first, second), nil)

	got, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, &ZarrAsset{
		ID: "a4", DatasetID: "D1", PackageID: "P1",
		URL: "https://x/a4", CreatedAt: "c4", Signing: sg,
	}, got)
}

func TestZarrResolve_NoneSelected(t *testing.T) {
	f := newZarrFixture(t)
	wrongType := readyAsset("a1", "https://x/a1", "c1")
	wrongType.AssetType = "figure"
	f.pkgs.set(listOf(nil, wrongType), nil)

	got, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)

	// The finding is memoized for 5 minutes.
	_, err = f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Equal(t, 1, f.pkgs.ListCalls())
	f.clock.Advance(5 * time.Minute)
	_, err = f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_MemoUntilSigningMargin(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(listOf(f.signing(time.Hour),
		readyAsset("a1", "https://x/a1", "c1")), nil)
	ctx := context.Background()

	first, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	second, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Same(t, first, second)
	assert.Equal(t, 1, f.pkgs.ListCalls())

	f.clock.Advance(54 * time.Minute)
	_, err = f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Equal(t, 1, f.pkgs.ListCalls(), "still before expiry - 5m")

	f.clock.Advance(time.Minute)
	_, err = f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Equal(t, 2, f.pkgs.ListCalls(), "at expiry - 5m")
}

func TestZarrResolve_RefreshSkipsMemoAndStoresResult(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(listOf(nil, readyAsset("a1", "https://x/a1", "c1")), nil)
	ctx := context.Background()

	first, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 1, f.pkgs.ListCalls())

	// The package loses its asset. The memo hides it until refresh.
	f.pkgs.set(listOf(nil), nil)
	got, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Same(t, first, got)
	assert.Equal(t, 1, f.pkgs.ListCalls())

	got, err = f.svc.Resolve(ctx, "D1", "P1", true)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Equal(t, 2, f.pkgs.ListCalls())

	// The refreshed finding is the new memo.
	got, err = f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_SigningInsideMarginIsNotMemoized(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(listOf(f.signing(4*time.Minute),
		readyAsset("a1", "https://x/a1", "c1")), nil)
	for i := 0; i < 2; i++ {
		got, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
		require.NoError(t, err)
		require.NotNil(t, got)
	}
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_UnsignedMemo5Minutes(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(listOf(nil, readyAsset("a1", "https://x/a1", "c1")), nil)
	ctx := context.Background()

	got, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, got.Signing)
	_, _ = f.svc.Resolve(ctx, "D1", "P1", false)
	assert.Equal(t, 1, f.pkgs.ListCalls())
	f.clock.Advance(5 * time.Minute)
	_, _ = f.svc.Resolve(ctx, "D1", "P1", false)
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_APIErrorIsLegacyAndNotMemoized(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(nil, errors.New("503 service unavailable"))
	ctx := context.Background()

	got, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)
	got, err = f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_CanceledContext(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(nil, context.Canceled)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got, err := f.svc.Resolve(ctx, "D1", "P1", false)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, got)

	ctx, cancel = context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	_, err = f.svc.Resolve(ctx, "D1", "P1", false)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestZarrResolve_NilPackageServiceIsLegacy(t *testing.T) {
	st := newFakeZarrStore()
	svc := newTimeseriesZarrService(st, nil, t.TempDir(), time.Now)
	got, err := svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// makeCacheDir creates a cache directory with a file in it for the asset.
func (f *zarrFixture) makeCacheDir(t *testing.T, assetID string) string {
	t.Helper()
	dir := filepath.Join(f.root, assetID)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "0"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "0", "x"),
		[]byte("x"), 0o644))
	return dir
}

func (f *zarrFixture) seedRow(t *testing.T, assetID, pkg, created string) {
	t.Helper()
	require.NoError(t, f.store.UpsertAsset(context.Background(),
		store.ZarrAssetRow{
			AssetID: assetID, DatasetID: "D1", PackageID: pkg,
			AssetURL: "https://x/" + assetID, CreatedAt: created,
			CachedAt: 1,
		}))
}

func TestZarrResolve_InvalidatesOtherAsset(t *testing.T) {
	f := newZarrFixture(t)
	oldDir := f.makeCacheDir(t, "old")
	f.seedRow(t, "old", "P1", "c0")
	otherPkgDir := f.makeCacheDir(t, "other")
	f.seedRow(t, "other", "P2", "c0")
	f.pkgs.set(listOf(nil, readyAsset("new", "https://x/new", "c1")), nil)

	_, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)

	assert.NoDirExists(t, oldDir)
	_, ok := f.store.row("old")
	assert.False(t, ok)
	row, ok := f.store.row("new")
	require.True(t, ok)
	assert.Equal(t, store.ZarrAssetRow{
		AssetID: "new", DatasetID: "D1", PackageID: "P1",
		AssetURL: "https://x/new", CreatedAt: "c1",
		CachedAt: zarrT0.Unix(),
	}, row)
	assert.DirExists(t, otherPkgDir, "another package is untouched")
	_, ok = f.store.row("other")
	assert.True(t, ok)
}

func TestZarrResolve_InvalidatesChangedCreatedAt(t *testing.T) {
	f := newZarrFixture(t)
	dir := f.makeCacheDir(t, "a1")
	f.seedRow(t, "a1", "P1", "c0")
	f.pkgs.set(listOf(nil, readyAsset("a1", "https://x/a1", "c1")), nil)

	_, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)

	assert.NoDirExists(t, dir)
	row, ok := f.store.row("a1")
	require.True(t, ok)
	assert.Equal(t, "c1", row.CreatedAt)
}

func TestZarrResolve_KeepsUnchangedAsset(t *testing.T) {
	f := newZarrFixture(t)
	dir := f.makeCacheDir(t, "a1")
	f.seedRow(t, "a1", "P1", "c1")
	f.pkgs.set(listOf(nil, readyAsset("a1", "https://x/a1", "c1")), nil)

	_, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)

	assert.DirExists(t, dir)
	row, ok := f.store.row("a1")
	require.True(t, ok)
	assert.Equal(t, zarrT0.Unix(), row.CachedAt, "cached_at is renewed")
}

func TestZarrResolve_NoAssetDropsEveryRow(t *testing.T) {
	f := newZarrFixture(t)
	dir := f.makeCacheDir(t, "a1")
	f.seedRow(t, "a1", "P1", "c1")
	f.pkgs.set(listOf(nil), nil)

	got, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.NoDirExists(t, dir)
	_, ok := f.store.row("a1")
	assert.False(t, ok)
}

// zarrServer serves the sample bundle with the signing of the fixture.
func zarrServer(t *testing.T, dir string) *zarrassettest.Server {
	t.Helper()
	srv := zarrassettest.New(t, dir)
	srv.SetAuth("p", "s", "k")
	return srv
}

// zarrAssetOn returns an asset served by srv. Its signing is valid for a
// day of real time, because the signer uses the real clock.
func zarrAssetOn(srv *zarrassettest.Server, id, pkg string) *ZarrAsset {
	return &ZarrAsset{
		ID: id, DatasetID: "D1", PackageID: pkg, URL: srv.URL,
		CreatedAt: "c1",
		Signing: &viewerassets.CloudFrontSigning{
			Policy: "p", Signature: "s", KeyPairID: "k",
			PolicyInfo: &viewerassets.PolicyInfo{
				ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
			},
		},
	}
}

func TestZarrOpen_ReturnsViewAndReusesIt(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	asset := zarrAssetOn(srv, "a1", "P1")

	v, err := f.svc.Open(context.Background(), asset)
	require.NoError(t, err)
	require.NotNil(t, v.bundle)
	assert.Same(t, asset, v.asset)
	assert.NotEmpty(t, v.bundle.Channels())
	requests := srv.TotalRequests()
	assert.Positive(t, requests)

	again, err := f.svc.Open(context.Background(), asset)
	require.NoError(t, err)
	assert.Same(t, v, again)
	assert.Equal(t, requests, srv.TotalRequests())
}

func TestZarrOpen_ErrorMapping(t *testing.T) {
	notBundle := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(notBundle, "zarr.json"),
		[]byte(`{"zarr_format":3,"node_type":"group","attributes":{}}`),
		0o644))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		dir  string
		prep func(*zarrassettest.Server)
		ctx  context.Context
		code codes.Code
	}{
		{name: "not a bundle", dir: notBundle, ctx: context.Background(),
			code: codes.FailedPrecondition},
		{name: "forbidden root", dir: zarrSampleDir,
			ctx: context.Background(), code: codes.Unavailable,
			prep: func(s *zarrassettest.Server) {
				s.SetForbidden("zarr.json", true)
			}},
		{name: "absent root", dir: t.TempDir(), ctx: context.Background(),
			code: codes.Unavailable},
		{name: "canceled", dir: zarrSampleDir, ctx: canceled,
			code: codes.Canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newZarrFixture(t)
			srv := zarrServer(t, tc.dir)
			if tc.prep != nil {
				tc.prep(srv)
			}
			v, err := f.svc.Open(tc.ctx, zarrAssetOn(srv, "a1", "P1"))
			require.Error(t, err)
			assert.Nil(t, v)
			st, ok := status.FromError(err)
			require.True(t, ok)
			assert.Equal(t, tc.code, st.Code(), st.Message())
			assert.Contains(t, st.Message(), "a1")
			assert.Empty(t, f.svc.views, "a failed open is not kept")
		})
	}
}

func TestZarrOpen_RejectsUnsafeAssetID(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	_, err := f.svc.Open(context.Background(),
		zarrAssetOn(srv, "../evil", "P1"))
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Zero(t, srv.TotalRequests())
}

func TestZarrOpen_LRUEvictsLeastRecentlyUsed(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	ctx := context.Background()
	assets := map[string]*ZarrAsset{}
	views := map[string]*bundleView{}
	open := func(id string) *bundleView {
		t.Helper()
		if assets[id] == nil {
			assets[id] = zarrAssetOn(srv, id, "P1")
		}
		v, err := f.svc.Open(ctx, assets[id])
		require.NoError(t, err)
		return v
	}

	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		views[id] = open(id)
	}
	// Using a1 makes a2 the least recently used.
	assert.Same(t, views["a1"], open("a1"))
	views["a5"] = open("a5")
	assert.Len(t, f.svc.views, zarrMaxViews)

	assert.Same(t, views["a1"], open("a1"), "a1 stays")
	assert.Same(t, views["a3"], open("a3"), "a3 stays")
	assert.Same(t, views["a5"], open("a5"), "a5 stays")
	reopened := open("a2")
	assert.NotSame(t, views["a2"], reopened, "a2 was evicted")
}

// openAssets opens an asset for each id, and gives each a cache dir and row.
func (f *zarrFixture) openAssets(t *testing.T, srv *zarrassettest.Server,
	pkg string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, err := f.svc.Open(context.Background(),
			zarrAssetOn(srv, id, pkg))
		require.NoError(t, err)
		f.makeCacheDir(t, id)
		f.seedRow(t, id, pkg, "c1")
	}
}

func (f *zarrFixture) viewIDs() []string {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	var ids []string
	for _, v := range f.svc.views {
		ids = append(ids, v.asset.ID)
	}
	return ids
}

func (f *zarrFixture) memoKeys() []string {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	var keys []string
	for k := range f.svc.memo {
		keys = append(keys, k)
	}
	return keys
}

func TestZarrResetCache_OnePackage(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	f.openAssets(t, srv, "P1", "a1")
	f.openAssets(t, srv, "P2", "a2")
	f.svc.memo[zarrMemoKey("D1", "P1")] = memoEntry{
		until: zarrT0.Add(time.Hour)}
	f.svc.memo[zarrMemoKey("D1", "P2")] = memoEntry{
		until: zarrT0.Add(time.Hour)}
	// A package id that ends in another id must not match.
	f.svc.memo[zarrMemoKey("D1", "XP1")] = memoEntry{
		until: zarrT0.Add(time.Hour)}

	require.NoError(t, f.svc.ResetCache(context.Background(), "P1", false))

	assert.NoDirExists(t, filepath.Join(f.root, "a1"))
	_, ok := f.store.row("a1")
	assert.False(t, ok)
	assert.Equal(t, []string{"a2"}, f.viewIDs())
	assert.ElementsMatch(t, []string{"D1/P2", "D1/XP1"}, f.memoKeys())
	assert.DirExists(t, filepath.Join(f.root, "a2"))
	_, ok = f.store.row("a2")
	assert.True(t, ok)
}

func TestZarrResetCache_All(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	f.openAssets(t, srv, "P1", "a1")
	f.openAssets(t, srv, "P2", "a2")
	orphan := f.makeCacheDir(t, "orphan")
	f.svc.memo[zarrMemoKey("D1", "P1")] = memoEntry{
		until: zarrT0.Add(time.Hour)}

	require.NoError(t, f.svc.ResetCache(context.Background(), "", true))

	rows, err := f.store.AllAssets(context.Background())
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.NoDirExists(t, orphan)
	entries, err := os.ReadDir(f.root)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Empty(t, f.viewIDs())
	assert.Empty(t, f.memoKeys())
}

func TestZarrResetCache_AllWithoutCacheRoot(t *testing.T) {
	f := newZarrFixture(t)
	require.NoError(t, f.svc.ResetCache(context.Background(), "", true))
}

func TestZarrResetCache_ThenResolveAsksAgain(t *testing.T) {
	f := newZarrFixture(t)
	f.pkgs.set(listOf(nil, readyAsset("a1", "https://x/a1", "c1")), nil)
	ctx := context.Background()
	_, err := f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	require.NoError(t, f.svc.ResetCache(ctx, "P1", false))
	_, err = f.svc.Resolve(ctx, "D1", "P1", false)
	require.NoError(t, err)
	assert.Equal(t, 2, f.pkgs.ListCalls())
}

func TestZarrResolve_InvalidationDropsOpenView(t *testing.T) {
	f := newZarrFixture(t)
	srv := zarrServer(t, zarrSampleDir)
	f.openAssets(t, srv, "P1", "old")
	require.Equal(t, []string{"old"}, f.viewIDs())
	f.pkgs.set(listOf(nil, readyAsset("new", "https://x/new", "c1")), nil)

	_, err := f.svc.Resolve(context.Background(), "D1", "P1", false)
	require.NoError(t, err)
	assert.Empty(t, f.viewIDs())
}
