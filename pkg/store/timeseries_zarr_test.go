package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func zarrRow(asset, pkg string) ZarrAssetRow {
	return ZarrAssetRow{
		AssetID:   asset,
		DatasetID: "N:dataset:zarr-test",
		PackageID: pkg,
		AssetURL:  "https://assets.example.com/" + asset + "/",
		CreatedAt: "2026-01-02T03:04:05Z",
		CachedAt:  1000,
	}
}

// cleanZarrRows removes the rows these tests create, now and at cleanup.
func cleanZarrRows(t *testing.T, s TimeseriesZarrStore, ids ...string) {
	t.Helper()
	del := func() {
		for _, id := range ids {
			require.NoError(t, s.DeleteAsset(context.Background(), id))
		}
	}
	del()
	t.Cleanup(del)
}

func TestZarrAssetUpsertAndOverwrite(t *testing.T) {
	ctx := context.Background()
	s := NewTimeseriesZarrStore(db)
	cleanZarrRows(t, s, "zarr-test-a")

	row := zarrRow("zarr-test-a", "N:package:zarr-test-1")
	require.NoError(t, s.UpsertAsset(ctx, row))

	got, err := s.AssetsForPackage(ctx, "N:package:zarr-test-1")
	require.NoError(t, err)
	assert.Equal(t, []ZarrAssetRow{row}, got)

	updated := row
	updated.DatasetID = "N:dataset:zarr-test-2"
	updated.PackageID = "N:package:zarr-test-2"
	updated.AssetURL = "https://assets.example.com/other/"
	updated.CreatedAt = "2026-02-03T04:05:06Z"
	updated.CachedAt = 2000
	require.NoError(t, s.UpsertAsset(ctx, updated))

	got, err = s.AssetsForPackage(ctx, "N:package:zarr-test-1")
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = s.AssetsForPackage(ctx, "N:package:zarr-test-2")
	require.NoError(t, err)
	assert.Equal(t, []ZarrAssetRow{updated}, got)
}

func TestZarrAssetsForPackage(t *testing.T) {
	ctx := context.Background()
	s := NewTimeseriesZarrStore(db)
	cleanZarrRows(t, s, "zarr-test-b", "zarr-test-c", "zarr-test-d")

	pkg := "N:package:zarr-test-by-package"
	// Insert out of order to check the asset_id ordering.
	require.NoError(t, s.UpsertAsset(ctx, zarrRow("zarr-test-c", pkg)))
	require.NoError(t, s.UpsertAsset(ctx, zarrRow("zarr-test-b", pkg)))
	require.NoError(t, s.UpsertAsset(
		ctx, zarrRow("zarr-test-d", "N:package:zarr-test-other")))

	got, err := s.AssetsForPackage(ctx, pkg)
	require.NoError(t, err)
	assert.Equal(t, []ZarrAssetRow{
		zarrRow("zarr-test-b", pkg),
		zarrRow("zarr-test-c", pkg),
	}, got)

	got, err = s.AssetsForPackage(ctx, "N:package:zarr-test-missing")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestZarrAllAssets(t *testing.T) {
	ctx := context.Background()
	s := NewTimeseriesZarrStore(db)
	cleanZarrRows(t, s, "zarr-test-e", "zarr-test-f")

	before, err := s.AllAssets(ctx)
	require.NoError(t, err)

	require.NoError(t, s.UpsertAsset(
		ctx, zarrRow("zarr-test-f", "N:package:zarr-test-all-2")))
	require.NoError(t, s.UpsertAsset(
		ctx, zarrRow("zarr-test-e", "N:package:zarr-test-all-1")))

	got, err := s.AllAssets(ctx)
	require.NoError(t, err)
	require.Len(t, got, len(before)+2)

	var ids []string
	for _, r := range got {
		ids = append(ids, r.AssetID)
	}
	assert.IsIncreasing(t, ids)
	assert.Contains(t, got, zarrRow("zarr-test-e", "N:package:zarr-test-all-1"))
	assert.Contains(t, got, zarrRow("zarr-test-f", "N:package:zarr-test-all-2"))
}

func TestZarrDeleteAsset(t *testing.T) {
	ctx := context.Background()
	s := NewTimeseriesZarrStore(db)
	cleanZarrRows(t, s, "zarr-test-g", "zarr-test-h")

	pkg := "N:package:zarr-test-delete"
	require.NoError(t, s.UpsertAsset(ctx, zarrRow("zarr-test-g", pkg)))
	require.NoError(t, s.UpsertAsset(ctx, zarrRow("zarr-test-h", pkg)))

	require.NoError(t, s.DeleteAsset(ctx, "zarr-test-g"))
	got, err := s.AssetsForPackage(ctx, pkg)
	require.NoError(t, err)
	assert.Equal(t, []ZarrAssetRow{zarrRow("zarr-test-h", pkg)}, got)

	// Deleting an id that is not there is not an error.
	assert.NoError(t, s.DeleteAsset(ctx, "zarr-test-g"))
	assert.NoError(t, s.DeleteAsset(ctx, "zarr-test-never-existed"))
}
