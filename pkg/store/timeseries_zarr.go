package store

import (
	"context"
	"database/sql"
)

// ZarrAssetRow is a cached timeseries-zarr viewer asset for a package.
type ZarrAssetRow struct {
	AssetID   string
	DatasetID string
	PackageID string
	AssetURL  string
	CreatedAt string
	CachedAt  int64
}

type TimeseriesZarrStore interface {
	// UpsertAsset inserts the row, or overwrites the existing row with the
	// same asset id.
	UpsertAsset(ctx context.Context, row ZarrAssetRow) error
	// AssetsForPackage returns the assets of a package ordered by asset id.
	AssetsForPackage(
		ctx context.Context,
		packageID string,
	) ([]ZarrAssetRow, error)
	// AllAssets returns every cached asset ordered by asset id.
	AllAssets(ctx context.Context) ([]ZarrAssetRow, error)
	// DeleteAsset removes an asset. Deleting an absent id is not an error.
	DeleteAsset(ctx context.Context, assetID string) error
}

func NewTimeseriesZarrStore(db *sql.DB) TimeseriesZarrStore {
	return &timeseriesZarrStore{db: db}
}

type timeseriesZarrStore struct {
	db *sql.DB
}

const zarrAssetColumns = `asset_id, dataset_id, package_id, asset_url,
    created_at, cached_at`

func (s *timeseriesZarrStore) UpsertAsset(
	ctx context.Context,
	row ZarrAssetRow,
) error {
	sqlStr := `INSERT INTO ts_zarr_asset (` + zarrAssetColumns + `)
    VALUES (?, ?, ?, ?, ?, ?)
    ON CONFLICT(asset_id) DO UPDATE SET
        dataset_id = excluded.dataset_id,
        package_id = excluded.package_id,
        asset_url = excluded.asset_url,
        created_at = excluded.created_at,
        cached_at = excluded.cached_at`

	_, err := s.db.ExecContext(
		ctx,
		sqlStr,
		row.AssetID,
		row.DatasetID,
		row.PackageID,
		row.AssetURL,
		row.CreatedAt,
		row.CachedAt,
	)
	return err
}

func (s *timeseriesZarrStore) AssetsForPackage(
	ctx context.Context,
	packageID string,
) ([]ZarrAssetRow, error) {
	sqlStr := `SELECT ` + zarrAssetColumns + `
    FROM ts_zarr_asset WHERE package_id = ? ORDER BY asset_id`

	return s.query(ctx, sqlStr, packageID)
}

func (s *timeseriesZarrStore) AllAssets(
	ctx context.Context,
) ([]ZarrAssetRow, error) {
	sqlStr := `SELECT ` + zarrAssetColumns + `
    FROM ts_zarr_asset ORDER BY asset_id`

	return s.query(ctx, sqlStr)
}

func (s *timeseriesZarrStore) DeleteAsset(
	ctx context.Context,
	assetID string,
) error {
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM ts_zarr_asset WHERE asset_id = ?`,
		assetID,
	)
	return err
}

func (s *timeseriesZarrStore) query(
	ctx context.Context,
	sqlStr string,
	args ...any,
) ([]ZarrAssetRow, error) {
	rows, err := s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var assets []ZarrAssetRow
	for rows.Next() {
		var r ZarrAssetRow
		err := rows.Scan(
			&r.AssetID,
			&r.DatasetID,
			&r.PackageID,
			&r.AssetURL,
			&r.CreatedAt,
			&r.CachedAt,
		)
		if err != nil {
			return nil, err
		}
		assets = append(assets, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return assets, nil
}
