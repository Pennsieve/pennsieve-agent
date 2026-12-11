# timeseries-zarr test fixtures

`sample.zarr` is a copy of `testdata/sample.zarr` from
github.com/pennsieve/timeseries-zarr-go at tag v0.1.0.

`events_all_columns` and `continuous_runs` are copies of
`testdata/conformance/events_all_columns` and
`testdata/conformance/continuous_runs` from the same tag.

- `events_all_columns` has 9 continuous channels (`raw-0` to `raw-8`, 64
  samples each at 1000 Hz) and one event channel at index 9 (`events`, 24
  events) with every column: durations, labels, values, text, channels
  (a 2 byte wide bitmask), and waveforms. Its `recording.json` sets the
  reference time to 2024-03-14T14:15:00Z.
- `continuous_runs` has one continuous channel at 1000 Hz with three runs
  (samples 0 to 1499, 2200 to 3199, and 3200 to 3999) and gaps between
  them. It has no `recording.json`.

To refresh them after a library bump, delete the directories and copy
the file trees from the module cache again:

    cd resources/test/tszarr
    lib="$(go list -m -f '{{.Dir}}' github.com/pennsieve/timeseries-zarr-go)"
    rm -rf sample.zarr events_all_columns continuous_runs
    cp -R "$lib/testdata/sample.zarr" sample.zarr
    cp -R "$lib/testdata/conformance/events_all_columns" .
    cp -R "$lib/testdata/conformance/continuous_runs" .
    chmod -R u+w sample.zarr events_all_columns continuous_runs

Then update the tag named above.
