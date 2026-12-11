CREATE TABLE IF NOT EXISTS ts_zarr_asset (
    asset_id   VARCHAR(255) PRIMARY KEY,
    dataset_id VARCHAR(255) NOT NULL,
    package_id VARCHAR(255) NOT NULL,
    asset_url  VARCHAR(1024) NOT NULL,
    created_at VARCHAR(64) NOT NULL,
    cached_at  INTEGER NOT NULL);

CREATE INDEX IF NOT EXISTS ts_zarr_asset_package
    ON ts_zarr_asset(package_id);
