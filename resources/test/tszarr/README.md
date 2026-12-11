# timeseries-zarr test fixtures

`sample.zarr` is a copy of `testdata/sample.zarr` from
github.com/pennsieve/timeseries-zarr-go at tag v0.1.0.

To refresh it after a library bump, delete the directory and copy the
file tree from the module cache again:

    rm -rf resources/test/tszarr/sample.zarr
    cp -R "$(go list -m -f '{{.Dir}}' \
      github.com/pennsieve/timeseries-zarr-go)/testdata/sample.zarr" \
      resources/test/tszarr/sample.zarr
    chmod -R u+w resources/test/tszarr/sample.zarr

Then update the tag named above.
