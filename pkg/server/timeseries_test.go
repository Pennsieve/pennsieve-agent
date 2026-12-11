package server

import (
	"os"
	"path/filepath"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/store"
)

// useTempHome points the home directory at a temp dir, so that the caches
// of the server never touch the real one. It returns the zarr cache root.
// os.UserHomeDir reads USERPROFILE on Windows and HOME elsewhere.
func (s *GRPCTestSuite) useTempHome() string {
	home := s.T().TempDir()
	s.T().Setenv("HOME", home)
	s.T().Setenv("USERPROFILE", home)
	return filepath.Join(home, ".pennsieve", "timeseries-zarr")
}

func (s *GRPCTestSuite) addZarrCache(root, assetID, pkg string) string {
	dir := filepath.Join(root, assetID)
	s.Require().NoError(os.MkdirAll(dir, 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(dir, "f"), []byte("x"),
		0o644))
	st := s.testServer.TimeseriesZarrStore()
	s.Require().NoError(st.UpsertAsset(s.ctx, store.ZarrAssetRow{
		AssetID: assetID, DatasetID: "D1", PackageID: pkg,
		AssetURL: "https://x/" + assetID, CreatedAt: "c1", CachedAt: 1,
	}))
	s.T().Cleanup(func() { _ = st.DeleteAsset(s.ctx, assetID) })
	return dir
}

func (s *GRPCTestSuite) TestResetCacheClearsZarrCacheOfPackage() {
	root := s.useTempHome()
	s.testServer.TimeseriesZarrService() // creates the root
	a1 := s.addZarrCache(root, "reset-a1", "N:package:reset-1")
	a2 := s.addZarrCache(root, "reset-a2", "N:package:reset-2")

	id := "N:package:reset-1"
	resp, err := s.grpcClient.ResetCache(s.ctx,
		&api.ResetCacheRequest{Id: &id})
	s.Require().NoError(err)
	s.Equal("Success", resp.Status)

	s.NoDirExists(a1)
	s.DirExists(a2)
	rows, err := s.testServer.TimeseriesZarrStore().
		AssetsForPackage(s.ctx, "N:package:reset-1")
	s.NoError(err)
	s.Empty(rows)
}

func (s *GRPCTestSuite) TestResetCacheClearsAllZarrCaches() {
	root := s.useTempHome()
	s.testServer.TimeseriesZarrService() // creates the root
	a1 := s.addZarrCache(root, "reset-a1", "N:package:reset-1")
	a2 := s.addZarrCache(root, "reset-a2", "N:package:reset-2")

	resp, err := s.grpcClient.ResetCache(s.ctx, &api.ResetCacheRequest{})
	s.Require().NoError(err)
	s.Equal("Success", resp.Status)

	s.NoDirExists(a1)
	s.NoDirExists(a2)
	rows, err := s.testServer.TimeseriesZarrStore().AllAssets(s.ctx)
	s.NoError(err)
	s.Empty(rows)
}
