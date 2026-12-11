package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/store"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/zarrasset"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/viewerassets"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// zarrSigningMargin is how long before its expiry a memoized signed
	// asset stops being served from the memo.
	zarrSigningMargin = 5 * time.Minute

	// zarrMemoTTL is how long the memo keeps an asset without signing
	// expiry, or the finding that a package has no asset.
	zarrMemoTTL = 5 * time.Minute

	// zarrMaxViews is the number of open bundles kept at once.
	zarrMaxViews = 4

	// zarrChunkCacheBytes is the byte budget of the decoded chunk cache
	// of one open bundle.
	zarrChunkCacheBytes = 32 << 20
)

// ZarrAsset is the timeseries-zarr viewer asset of a package.
type ZarrAsset struct {
	ID        string
	DatasetID string
	PackageID string
	// URL is the asset URL, the root of the bundle.
	URL       string
	CreatedAt string
	// Signing is nil when the service sent no CloudFront signing.
	Signing *viewerassets.CloudFrontSigning
}

// TimeseriesZarrService finds the timeseries-zarr asset of a package and
// opens it.
type TimeseriesZarrService interface {
	// Resolve returns the ready timeseries-zarr asset of the package. It
	// returns nil, nil when the package has none, or when the asset
	// lookup fails for any reason but a canceled or expired ctx: the
	// package is then served from the legacy time series API. A true
	// refresh skips the memo for this call and stores the new finding.
	Resolve(ctx context.Context, datasetID, packageID string,
		refresh bool) (*ZarrAsset, error)
	// Open returns the open bundle of the asset. A failure is a gRPC
	// status error.
	Open(ctx context.Context, asset *ZarrAsset) (*bundleView, error)
	// Channels lists the channels of the asset: the continuous ones, and
	// the event ones when includeEvents is set. It opens the bundle. A
	// failure is a gRPC status error.
	Channels(ctx context.Context, asset *ZarrAsset, includeEvents bool,
	) ([]*api.TimeseriesChannel, error)
	// StreamRange sends the samples of the channels and the window of the
	// request: a CHANNEL_INFO message for every channel, and then
	// RANGE_DATA messages. An id that names no continuous channel gets an
	// ERROR message, and the others go on. It opens the bundle. A failure
	// is a gRPC status error, and so is the error of send, which ends the
	// stream. A canceled ctx stops the reads.
	StreamRange(ctx context.Context, asset *ZarrAsset,
		req *api.GetTimeseriesRangeRequest,
		send func(*api.GetTimeseriesRangeResponse) error) error
	// StreamEvents sends the events of the event channels and the window
	// of the request: an EventChannelInfo message for every channel, and
	// then the events in batches. An id that names no event channel gets
	// an error message, and the others go on. It opens the bundle. A
	// failure is a gRPC status error, and so is the error of send, which
	// ends the stream. A canceled ctx stops the reads.
	StreamEvents(ctx context.Context, asset *ZarrAsset,
		req *api.GetTimeseriesEventsRequest,
		send func(*api.GetTimeseriesEventsResponse) error) error
	// ResetCache drops the cached data of one package, or of every
	// package when all is set.
	ResetCache(ctx context.Context, packageID string, all bool) error
}

type memoEntry struct {
	// asset is nil when the package has no timeseries-zarr asset.
	asset *ZarrAsset
	until time.Time
}

type timeseriesZarrService struct {
	store     store.TimeseriesZarrStore
	pkgs      pennsieve.PackageService
	cacheRoot string
	now       func() time.Time

	mu sync.Mutex
	// memo is keyed by dataset id + "/" + package id.
	memo map[string]memoEntry
	// views holds the open bundles, least recently used first.
	views []*bundleView
}

// NewTimeseriesZarrService returns the service. cacheRoot is the directory
// that holds one cache directory per asset. A nil pkgs makes every package
// legacy.
func NewTimeseriesZarrService(st store.TimeseriesZarrStore,
	pkgs pennsieve.PackageService, cacheRoot string) TimeseriesZarrService {
	return newTimeseriesZarrService(st, pkgs, cacheRoot, time.Now)
}

func newTimeseriesZarrService(st store.TimeseriesZarrStore,
	pkgs pennsieve.PackageService, cacheRoot string,
	now func() time.Time) *timeseriesZarrService {
	return &timeseriesZarrService{
		store:     st,
		pkgs:      pkgs,
		cacheRoot: cacheRoot,
		now:       now,
		memo:      map[string]memoEntry{},
	}
}

func zarrMemoKey(datasetID, packageID string) string {
	return datasetID + "/" + packageID
}

func (s *timeseriesZarrService) Resolve(ctx context.Context,
	datasetID, packageID string, refresh bool) (*ZarrAsset, error) {
	key := zarrMemoKey(datasetID, packageID)
	s.mu.Lock()
	e, ok := s.memo[key]
	s.mu.Unlock()
	if ok && !refresh && s.now().Before(e.until) {
		return e.asset, nil
	}
	if s.pkgs == nil {
		log.Warn("timeseries-zarr: no Pennsieve client, using legacy")
		return nil, nil
	}

	resp, err := s.pkgs.GetViewerAssets(ctx, datasetID, packageID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		log.Warnf("timeseries-zarr: list assets of package %s: %v",
			packageID, err)
		return nil, nil
	}

	asset := selectZarrAsset(resp, datasetID, packageID)
	s.reconcile(ctx, packageID, asset)
	s.remember(key, asset)
	return asset, nil
}

// selectZarrAsset returns the first ready timeseries-zarr asset that has a
// URL, or nil.
func selectZarrAsset(resp *viewerassets.ListViewerAssetsResponse,
	datasetID, packageID string) *ZarrAsset {
	if resp == nil {
		return nil
	}
	for _, a := range resp.Assets {
		if a.AssetType != viewerassets.AssetTypeTimeseriesZarr ||
			a.Status != viewerassets.StatusReady || a.AssetURL == "" {
			continue
		}
		return &ZarrAsset{
			ID:        a.ID,
			DatasetID: datasetID,
			PackageID: packageID,
			URL:       a.AssetURL,
			CreatedAt: a.CreatedAt,
			Signing:   resp.CloudFront,
		}
	}
	return nil
}

// reconcile makes the cache rows of the package agree with the selected
// asset. A row of any other asset, or of the same asset with another
// created_at, loses its cache directory, its row, and its open view. The
// cache is an optimization, so a failure is logged and not returned.
func (s *timeseriesZarrService) reconcile(ctx context.Context,
	packageID string, asset *ZarrAsset) {
	rows, err := s.store.AssetsForPackage(ctx, packageID)
	if err != nil {
		log.Warnf("timeseries-zarr: read cached assets of package %s: %v",
			packageID, err)
	}
	for _, row := range rows {
		if asset != nil && row.AssetID == asset.ID &&
			row.CreatedAt == asset.CreatedAt {
			continue
		}
		if err := s.dropAsset(ctx, row.AssetID); err != nil {
			log.Warnf("timeseries-zarr: drop cached asset %s: %v",
				row.AssetID, err)
		}
	}
	if asset == nil {
		return
	}
	err = s.store.UpsertAsset(ctx, store.ZarrAssetRow{
		AssetID:   asset.ID,
		DatasetID: asset.DatasetID,
		PackageID: asset.PackageID,
		AssetURL:  asset.URL,
		CreatedAt: asset.CreatedAt,
		CachedAt:  s.now().Unix(),
	})
	if err != nil {
		log.Warnf("timeseries-zarr: record asset %s: %v", asset.ID, err)
	}
}

// dropAsset removes the cache directory, the row, and the open view of an
// asset, and returns the joined errors.
func (s *timeseriesZarrService) dropAsset(ctx context.Context,
	assetID string) error {
	s.mu.Lock()
	s.removeViews(func(v *bundleView) bool { return v.asset.ID == assetID })
	s.mu.Unlock()

	var errs []error
	dir, err := zarrasset.CacheDir(s.cacheRoot, assetID)
	if err != nil {
		errs = append(errs, err)
	} else if err := os.RemoveAll(dir); err != nil {
		errs = append(errs, err)
	}
	if err := s.store.DeleteAsset(ctx, assetID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// removeViews drops the views that match. The caller holds mu.
func (s *timeseriesZarrService) removeViews(match func(*bundleView) bool) {
	kept := s.views[:0]
	for _, v := range s.views {
		if !match(v) {
			kept = append(kept, v)
		}
	}
	for i := len(kept); i < len(s.views); i++ {
		s.views[i] = nil
	}
	s.views = kept
}

// remember memoizes the result of a lookup: until the signing is within
// its margin of expiry when the asset is signed, and for zarrMemoTTL
// otherwise. A signed asset that is already inside the margin is not kept.
func (s *timeseriesZarrService) remember(key string, asset *ZarrAsset) {
	now := s.now()
	until := now.Add(zarrMemoTTL)
	if asset != nil && asset.Signing != nil {
		if exp, ok := zarrasset.SigningExpiry(asset.Signing); ok {
			until = exp.Add(-zarrSigningMargin)
		}
	}
	if !now.Before(until) {
		return
	}
	s.mu.Lock()
	s.memo[key] = memoEntry{asset: asset, until: until}
	s.mu.Unlock()
}

func (s *timeseriesZarrService) Open(ctx context.Context, asset *ZarrAsset,
) (*bundleView, error) {
	if v := s.cachedView(asset.ID); v != nil {
		return v, nil
	}

	dir, err := zarrasset.CacheDir(s.cacheRoot, asset.ID)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"timeseries-zarr asset %s: %v", asset.ID, err)
	}
	signer := zarrasset.NewSigner(s.pkgs, asset.DatasetID, asset.ID,
		asset.Signing)
	st := zarrasset.NewStore(asset.URL, dir, signer, nil)
	bundle, err := tszarr.Open(ctx, st,
		&tszarr.Options{CacheBytes: zarrChunkCacheBytes})
	if err != nil {
		return nil, openError(asset.ID, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.touch(asset.ID); v != nil {
		return v, nil
	}
	v := newBundleView(asset, bundle)
	s.views = append(s.views, v)
	if len(s.views) > zarrMaxViews {
		s.views[0] = nil
		s.views = s.views[1:]
	}
	return v, nil
}

func (s *timeseriesZarrService) cachedView(assetID string) *bundleView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.touch(assetID)
}

// touch returns the view of the asset and makes it the most recently used.
// It returns nil when there is none. The caller holds mu.
func (s *timeseriesZarrService) touch(assetID string) *bundleView {
	for i, v := range s.views {
		if v.asset.ID == assetID {
			copy(s.views[i:], s.views[i+1:])
			s.views[len(s.views)-1] = v
			return v
		}
	}
	return nil
}

// openError maps an error of tszarr.Open to a gRPC status that names the
// asset and carries the library message.
func openError(assetID string, err error) error {
	// Everything else, a store.ErrForbidden, a network error, or a 5xx
	// answer, is Unavailable.
	code := codes.Unavailable
	switch {
	case errors.Is(err, tszarr.ErrNotBundle),
		errors.Is(err, tszarr.ErrUnsupportedVersion),
		errors.Is(err, tszarr.ErrInvalidBundle):
		code = codes.FailedPrecondition
	case errors.Is(err, context.Canceled):
		code = codes.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		code = codes.DeadlineExceeded
	}
	return status.Errorf(code, "timeseries-zarr asset %s: %v", assetID, err)
}

func (s *timeseriesZarrService) ResetCache(ctx context.Context,
	packageID string, all bool) error {
	if all {
		return s.resetAll(ctx)
	}
	var errs []error
	rows, err := s.store.AssetsForPackage(ctx, packageID)
	if err != nil {
		errs = append(errs, err)
	}
	for _, row := range rows {
		if err := s.dropAsset(ctx, row.AssetID); err != nil {
			errs = append(errs, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeViews(func(v *bundleView) bool {
		return v.asset.PackageID == packageID
	})
	for key := range s.memo {
		if strings.HasSuffix(key, "/"+packageID) {
			delete(s.memo, key)
		}
	}
	return errors.Join(errs...)
}

func (s *timeseriesZarrService) resetAll(ctx context.Context) error {
	var errs []error
	rows, err := s.store.AllAssets(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, row := range rows {
		if err := s.store.DeleteAsset(ctx, row.AssetID); err != nil {
			errs = append(errs, err)
		}
	}
	// Remove every child of the root, which also clears orphan
	// directories that have no row.
	entries, err := os.ReadDir(s.cacheRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, e := range entries {
		p := filepath.Join(s.cacheRoot, e.Name())
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.memo = map[string]memoEntry{}
	for i := range s.views {
		s.views[i] = nil
	}
	s.views = nil
	return errors.Join(errs...)
}
