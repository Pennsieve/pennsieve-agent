package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/pennsieve/timeseries-zarr-go/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	zarrEventsDir = "../../resources/test/tszarr/events_all_columns"
	zarrRunsDir   = "../../resources/test/tszarr/continuous_runs"
)

// openLocalView opens the bundle in dir straight from disk.
func openLocalView(t *testing.T, dir string) *bundleView {
	t.Helper()
	b, err := tszarr.Open(context.Background(), store.NewFileStore(dir),
		nil)
	require.NoError(t, err)
	return newBundleView(&ZarrAsset{ID: "a1"}, b)
}

// editedEventsBundle copies the root metadata of events_all_columns to a
// temp dir after edit changed the "tsz" attributes of its channels, which
// edit receives by channel index. Only the root metadata is copied: the
// bundle opens from it.
func editedEventsBundle(t *testing.T,
	edit func(tsz map[string]map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(zarrEventsDir, "zarr.json"))
	require.NoError(t, err)
	var root map[string]any
	require.NoError(t, json.Unmarshal(raw, &root))
	cm := root["consolidated_metadata"].(map[string]any)
	meta := cm["metadata"].(map[string]any)

	tsz := map[string]map[string]any{}
	for _, idx := range []string{"0", "1", "2", "3", "4", "5", "6", "7",
		"8", "9"} {
		attrs := meta[idx].(map[string]any)["attributes"].(map[string]any)
		tsz[idx] = attrs["tsz"].(map[string]any)
	}
	edit(tsz)

	out, err := json.Marshal(root)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "zarr.json"), out,
		0o644))
	rec, err := os.ReadFile(filepath.Join(zarrEventsDir, "recording.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "recording.json"),
		rec, 0o644))
	return dir
}

func TestBundleView_UniqueIDsAreExposed(t *testing.T) {
	v := openLocalView(t, zarrSampleDir)

	assert.Equal(t,
		[]string{"sineA", "sineB", "noise", "pausedA", "unitA", "marks"},
		v.ids)
	for i, id := range v.ids {
		ch, ok := v.byID[id]
		require.True(t, ok, id)
		assert.Equal(t, i, ch.Info().Index)
		assert.Equal(t, id, v.idOf(i))
	}
	assert.Len(t, v.byID, 6)
}

func TestBundleView_MissingIDFallsBackToIndexForEveryChannel(t *testing.T) {
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		delete(tsz["4"], "id")
	})
	v := openLocalView(t, dir)

	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8",
		"9"}, v.ids)
	assert.Contains(t, v.byID, "9")
	assert.Equal(t, "event", v.byID["9"].Info().Kind.String())
}

func TestBundleView_EmptyIDFallsBackToIndex(t *testing.T) {
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["0"]["id"] = ""
	})
	v := openLocalView(t, dir)
	assert.Equal(t, "0", v.idOf(0))
	assert.Equal(t, "7", v.idOf(7))
}

func TestBundleView_DuplicateIDFallsBackToIndexForEveryChannel(t *testing.T) {
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["8"]["id"] = "raw-0"
	})
	v := openLocalView(t, dir)

	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8",
		"9"}, v.ids)
	assert.NotContains(t, v.byID, "raw-0")
	assert.Len(t, v.byID, 10)
}

func TestBundleView_IDOfIndexWithoutChannel(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	assert.Equal(t, "raw-3", v.idOf(3))
	assert.Equal(t, "events", v.idOf(9))
	assert.Equal(t, "10", v.idOf(10), "past the last channel")
	assert.Equal(t, "57", v.idOf(57))
	assert.Equal(t, "-1", v.idOf(-1))
}

func TestBundleView_ReferenceUs(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		want int64
	}{
		{"sample.zarr", zarrSampleDir,
			time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro()},
		{"events_all_columns", zarrEventsDir,
			time.Date(2024, 3, 14, 14, 15, 0, 0, time.UTC).UnixMicro()},
		{"no recording.json", zarrRunsDir, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := openLocalView(t, tc.dir)
			assert.Equal(t, tc.want, v.referenceUs)
		})
	}
	// Spell out the two values the plan names.
	assert.Equal(t, int64(1_704_067_200_000_000),
		openLocalView(t, zarrSampleDir).referenceUs)
	assert.Equal(t, int64(1_710_425_700_000_000),
		openLocalView(t, zarrEventsDir).referenceUs)
}

func TestBundleView_AbsAndToBundle(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	assert.Equal(t, v.referenceUs+1235, v.abs(1234.5))
	assert.Equal(t, v.referenceUs+1234, v.abs(1234.4))
	assert.Equal(t, v.referenceUs-5, v.abs(-5))
	assert.Equal(t, int64(42), v.toBundle(v.referenceUs+42))
	assert.Equal(t, int64(-3), v.toBundle(v.referenceUs-3))

	noRef := openLocalView(t, zarrRunsDir)
	assert.Equal(t, int64(7), noRef.abs(7))
	assert.Equal(t, int64(7), noRef.toBundle(7))
}
