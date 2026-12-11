package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBundleChannels_ContinuousOnly(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	got, err := v.channels(context.Background(), false)
	require.NoError(t, err)
	require.Len(t, got, 9)
	for i, c := range got {
		assert.Equal(t, v.idOf(i), c.Id)
		assert.Equal(t, "continuous", c.Kind)
		assert.Equal(t, "uV", c.Unit)
		assert.Equal(t, float32(1000), c.Rate)
		assert.Equal(t, 1000.0, c.RateHz)
		assert.Equal(t, uint64(v.referenceUs), c.StartTime)
		// 64 samples at 1000 Hz end 64 ms after the start.
		assert.Equal(t, uint64(v.referenceUs+64_000), c.EndTime)
	}
	assert.Equal(t, "raw-0", got[0].Name)
}

func TestBundleChannels_IncludeEvents(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	got, err := v.channels(context.Background(), true)
	require.NoError(t, err)
	require.Len(t, got, 10)
	ev := got[9]
	assert.Equal(t, "events", ev.Id)
	assert.Equal(t, "event", ev.Kind)
	assert.Zero(t, ev.Rate)
	assert.Zero(t, ev.RateHz)

	ch, ok := v.byID["events"]
	require.True(t, ok)
	first, last, err := eventRange(t, v, ch)
	require.NoError(t, err)
	assert.Equal(t, uint64(v.referenceUs+first), ev.StartTime)
	assert.Equal(t, uint64(v.referenceUs+last), ev.EndTime)
	assert.Less(t, ev.StartTime, ev.EndTime)
}

func TestBundleChannels_NoReferenceStartsAtOffset(t *testing.T) {
	v := openLocalView(t, zarrRunsDir)

	got, err := v.channels(context.Background(), true)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "continuous_runs", got[0].Id)
	assert.Equal(t, uint64(0), got[0].StartTime)
	// The last run is 800 samples from 3,200,450 us, so it ends at
	// 4,000,450 us.
	assert.Equal(t, uint64(4_000_450), got[0].EndTime)
}

func TestBundleChannels_NegativeAbsoluteTime(t *testing.T) {
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["2"]["offset_us"] = -5_000_000
	})
	// Without a reference time the offset is the absolute time.
	require.NoError(t, os.Remove(filepath.Join(dir, "recording.json")))
	v := openLocalView(t, dir)

	got, err := v.channels(context.Background(), false)
	assert.Nil(t, got)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.FailedPrecondition, st.Code())
	assert.Contains(t, st.Message(), "raw-2")
	assert.Contains(t, st.Message(), "a1")
}

// eventRange returns the first and last event times of an event channel.
func eventRange(t *testing.T, v *bundleView, ch tszarr.Channel,
) (int64, int64, error) {
	t.Helper()
	ev, ok := ch.(*tszarr.EventChannel)
	require.True(t, ok)
	return ev.TimeRangeUs(context.Background())
}
