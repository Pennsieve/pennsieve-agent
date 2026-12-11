package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// eventsRef is the reference time of events_all_columns in microseconds.
const eventsRef = int64(1710425700000000)

// eventIDs are the exposed ids of events_all_columns by channel index.
var eventIDs = []string{"raw-0", "raw-1", "raw-2", "raw-3", "raw-4",
	"raw-5", "raw-6", "raw-7", "raw-8", "events"}

// collectEvents runs streamEvents and returns the messages it sent.
func collectEvents(t *testing.T, v *bundleView,
	req *api.GetTimeseriesEventsRequest,
) ([]*api.GetTimeseriesEventsResponse, error) {
	t.Helper()
	var msgs []*api.GetTimeseriesEventsResponse
	err := v.streamEvents(context.Background(), req,
		func(m *api.GetTimeseriesEventsResponse) error {
			msgs = append(msgs, m)
			return nil
		})
	return msgs, err
}

// eventBatches returns the batches of the messages for a channel.
func eventBatches(msgs []*api.GetTimeseriesEventsResponse, id string,
) []*api.EventBatch {
	var out []*api.EventBatch
	for _, m := range msgs {
		if b := m.GetEvents(); b != nil && b.ChannelId == id {
			out = append(out, b)
		}
	}
	return out
}

// libraryEvents reads the window of an event channel with the library and
// joins the batches.
func libraryEvents(t *testing.T, ch *tszarr.EventChannel, start, end int64,
	waveforms bool) tszarr.EventBatch {
	t.Helper()
	var all tszarr.EventBatch
	opts := &tszarr.EventReadOptions{Waveforms: waveforms}
	for b, err := range ch.Read(context.Background(), start, end, opts) {
		require.NoError(t, err)
		all.TimesUs = append(all.TimesUs, b.TimesUs...)
		all.DurationsUs = append(all.DurationsUs, b.DurationsUs...)
		all.Labels = append(all.Labels, b.Labels...)
		all.Values = append(all.Values, b.Values...)
		all.Text = append(all.Text, b.Text...)
		all.Channels = append(all.Channels, b.Channels...)
		all.Waveforms = append(all.Waveforms, b.Waveforms...)
	}
	return all
}

// requireBatches fails unless the batches hold, joined in order, exactly
// the events of the library read: the times shifted by ref, the labels
// widened, the channel indices turned into ids, and every column that the
// read lacks empty. It also checks that every column of a batch has one
// entry per event.
func requireBatches(t *testing.T, ref int64, ids []string,
	want tszarr.EventBatch, got []*api.EventBatch) {
	t.Helper()
	var times, durs []int64
	var labels []uint32
	var values, waves []float32
	var text []string
	var sets [][]string
	for _, b := range got {
		n := len(b.TimesUs)
		require.NotZero(t, n, "empty batch")
		for name, l := range map[string]int{
			"durations": len(b.DurationsUs), "labels": len(b.Labels),
			"values": len(b.Values), "text": len(b.Text),
			"channels": len(b.Channels),
		} {
			require.True(t, l == 0 || l == n, "%s has %d of %d", name, l, n)
		}
		if len(b.Waveforms) > 0 {
			require.Zero(t, len(b.Waveforms)%n)
		}
		times = append(times, b.TimesUs...)
		durs = append(durs, b.DurationsUs...)
		labels = append(labels, b.Labels...)
		values = append(values, b.Values...)
		text = append(text, b.Text...)
		waves = append(waves, b.Waveforms...)
		for _, set := range b.Channels {
			sets = append(sets, set.ChannelIds)
		}
	}

	wantTimes := make([]int64, len(want.TimesUs))
	for i, tm := range want.TimesUs {
		wantTimes[i] = ref + tm
	}
	assert.Equal(t, orNil(wantTimes), orNil(times), "times")
	assert.Equal(t, orNil(want.DurationsUs), orNil(durs), "durations")
	var wantLabels []uint32
	for _, l := range want.Labels {
		wantLabels = append(wantLabels, uint32(l))
	}
	assert.Equal(t, wantLabels, labels, "labels")
	assert.Equal(t, bits(want.Values), bits(values), "values")
	assert.Equal(t, orNil(want.Text), orNil(text), "text")
	var wantSets [][]string
	for _, set := range want.Channels {
		names := []string{}
		for _, i := range set {
			names = append(names, ids[i])
		}
		wantSets = append(wantSets, names)
	}
	assert.Equal(t, wantSets, sets, "channel sets")
	assert.Equal(t, bits(want.Waveforms), bits(waves), "waveforms")
}

// bits returns the bit patterns of the values, so that NaN equals NaN. An
// empty list is nil.
func bits(f []float32) []uint32 {
	var out []uint32
	for _, v := range f {
		out = append(out, math.Float32bits(v))
	}
	return out
}

// orNil turns an empty slice into nil, so that an absent column and an
// empty one compare equal.
func orNil[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

func TestStreamEvents_AllColumnsMatchTheLibrary(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	ch := v.bundle.Events()[0]

	for _, waveforms := range []bool{false, true} {
		t.Run(fmt.Sprintf("waveforms=%v", waveforms), func(t *testing.T) {
			msgs, err := collectEvents(t, v,
				&api.GetTimeseriesEventsRequest{
					IncludeWaveforms: waveforms,
				})
			require.NoError(t, err)

			// The info comes first, then the batches.
			info := msgs[0].GetChannel()
			require.NotNil(t, info)
			assert.Equal(t, "events", info.Id)
			assert.Equal(t, ch.Name, info.Name)
			assert.Equal(t, int64(24), info.NumEvents)
			assert.Equal(t, []string{"spike", "burst", "artifact"},
				info.LabelNames)
			assert.True(t, info.HasDurations && info.HasLabels &&
				info.HasValues && info.HasText && info.HasChannels &&
				info.HasWaveforms)
			assert.Equal(t, int32(8), info.WaveformPoints)
			assert.Equal(t, int32(2), info.WaveformEventSample)
			assert.InDelta(t, 33.333333333333336, info.WaveformPeriodUs, 0)
			for _, m := range msgs[1:] {
				require.NotNil(t, m.GetEvents())
			}

			want := libraryEvents(t, ch, math.MinInt64, math.MaxInt64,
				waveforms)
			require.Len(t, want.TimesUs, 24)
			if waveforms {
				require.Len(t, want.Waveforms, 24*8)
			} else {
				require.Empty(t, want.Waveforms)
			}
			requireBatches(t, eventsRef, eventIDs, want,
				eventBatches(msgs, "events"))
		})
	}
}

func TestStreamEvents_Bounds(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	ch := v.bundle.Events()[0]
	all := libraryEvents(t, ch, math.MinInt64, math.MaxInt64, false)
	lo, hi := all.TimesUs[6], all.TimesUs[17]

	tests := []struct {
		name       string
		start, end *int64
		bs, be     int64 // the bounds in bundle time
	}{
		{"open", nil, nil, math.MinInt64, math.MaxInt64},
		{"start only", i64(eventsRef + lo), nil, lo, math.MaxInt64},
		{"end only", nil, i64(eventsRef + hi), math.MinInt64, hi},
		{"both", i64(eventsRef + lo), i64(eventsRef + hi), lo, hi},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := collectEvents(t, v,
				&api.GetTimeseriesEventsRequest{
					StartUs: tc.start, EndUs: tc.end,
				})
			require.NoError(t, err)
			want := libraryEvents(t, ch, tc.bs, tc.be, false)
			require.NotEmpty(t, want.TimesUs)
			requireBatches(t, eventsRef, eventIDs, want,
				eventBatches(msgs, "events"))
		})
	}

	t.Run("bounds are not mixed up", func(t *testing.T) {
		msgs, err := collectEvents(t, v,
			&api.GetTimeseriesEventsRequest{
				StartUs: i64(eventsRef + lo), EndUs: i64(eventsRef + hi),
			})
		require.NoError(t, err)
		n := 0
		for _, b := range eventBatches(msgs, "events") {
			n += len(b.TimesUs)
		}
		assert.Less(t, n, len(all.TimesUs))
	})
}

func TestStreamEvents_EmptyWindowSendsOnlyInfo(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	msgs, err := collectEvents(t, v, &api.GetTimeseriesEventsRequest{
		StartUs: i64(eventsRef + 10), EndUs: i64(eventsRef + 10),
	})
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.NotNil(t, msgs[0].GetChannel())
}

func TestStreamEvents_SampleBundleBatches(t *testing.T) {
	v := openLocalView(t, zarrSampleDir)
	units := v.bundle.Events()[0]
	require.Equal(t, int64(70000), units.NumEvents)

	msgs, err := collectEvents(t, v, &api.GetTimeseriesEventsRequest{
		ChannelIds: []string{"unitA"},
	})
	require.NoError(t, err)

	// The library batches are 16384 events, and no message holds more.
	batches := eventBatches(msgs, "unitA")
	assert.Len(t, batches, 5)
	for _, b := range batches {
		assert.LessOrEqual(t, len(b.TimesUs), zarrEventsMaxEvents)
		assert.Empty(t, b.Waveforms, "unitA has no waveforms")
		assert.Empty(t, b.DurationsUs)
		assert.Empty(t, b.Channels)
	}
	want := libraryEvents(t, units, math.MinInt64, math.MaxInt64, false)
	requireBatches(t, v.referenceUs, nil, want, batches)
}

func TestStreamEvents_NoIDsMeansEveryEventChannel(t *testing.T) {
	v := openLocalView(t, zarrSampleDir)
	msgs, err := collectEvents(t, v, &api.GetTimeseriesEventsRequest{})
	require.NoError(t, err)

	var infos []string
	for _, m := range msgs {
		if c := m.GetChannel(); c != nil {
			infos = append(infos, c.Id)
		}
	}
	assert.Equal(t, []string{"unitA", "marks"}, infos)
	// Both infos come before the first batch.
	assert.NotNil(t, msgs[1].GetChannel())
	assert.NotNil(t, msgs[2].GetEvents())
	assert.Equal(t, "unitA", msgs[2].GetEvents().ChannelId)
}

func TestStreamEvents_UnknownAndContinuousIDsSendErrors(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	msgs, err := collectEvents(t, v, &api.GetTimeseriesEventsRequest{
		ChannelIds: []string{"nope", "raw-1", "events", "nope", "events"},
	})
	require.NoError(t, err)

	var errs []string
	for _, m := range msgs {
		if e := m.GetError(); e != nil {
			errs = append(errs, e.Info)
		}
	}
	require.Len(t, errs, 2, "a repeated id counts once")
	assert.Equal(t, "channel nope not found", errs[0])
	assert.Contains(t, errs[1], "channel raw-1 is a continuous channel")
	assert.Contains(t, errs[1], "GetTimeseriesRangeForChannels")

	// The stream goes on with the event channel: errors, info, events.
	require.Len(t, msgs, 2+1+len(eventBatches(msgs, "events")))
	assert.NotNil(t, msgs[2].GetChannel())
	assert.Equal(t, "events", msgs[2].GetChannel().Id)
	assert.NotEmpty(t, eventBatches(msgs, "events"))
}

func TestStreamEvents_ChannelSetsFallBackToIndices(t *testing.T) {
	// A duplicate id makes the API expose the index of every channel.
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["1"]["id"] = tsz["0"]["id"]
	})
	v := openLocalView(t, dir)
	ch := v.bundle.Events()[0]
	require.Equal(t, "9", v.idOf(ch.Index))

	msgs, err := collectEvents(t, v, &api.GetTimeseriesEventsRequest{})
	require.NoError(t, err)

	ids := make([]string, 10)
	for i := range ids {
		ids[i] = fmt.Sprint(i)
	}
	assert.Equal(t, "9", msgs[0].GetChannel().Id)
	want := libraryEvents(t, ch, math.MinInt64, math.MaxInt64, false)
	requireBatches(t, eventsRef, ids, want, eventBatches(msgs, "9"))
}

func TestStreamEvents_SendErrorStopsTheStream(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	boom := errors.New("boom")
	n := 0
	err := v.streamEvents(context.Background(),
		&api.GetTimeseriesEventsRequest{},
		func(*api.GetTimeseriesEventsResponse) error {
			n++
			if n == 2 {
				return boom
			}
			return nil
		})
	assert.Equal(t, boom, err)
	assert.Equal(t, 2, n)
}

func TestStreamEvents_CanceledContext(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := v.streamEvents(ctx, &api.GetTimeseriesEventsRequest{},
		func(*api.GetTimeseriesEventsResponse) error { return nil })
	require.Error(t, err)
	assert.Equal(t, codes.Canceled, status.Code(err), err)
}

// batchOf returns a batch of n events with a time, a label, and a text of
// textLen bytes each, and points waveform samples per event.
func batchOf(n, textLen, points int) *api.EventBatch {
	b := &api.EventBatch{ChannelId: "c"}
	for i := 0; i < n; i++ {
		b.TimesUs = append(b.TimesUs, int64(i))
		b.Labels = append(b.Labels, uint32(i))
		if textLen >= 0 {
			b.Text = append(b.Text, strings.Repeat("x", textLen))
		}
		for j := 0; j < points; j++ {
			b.Waveforms = append(b.Waveforms, float32(i*1000+j))
		}
	}
	return b
}

// batchSize estimates the size of a whole batch.
func batchSize(b *api.EventBatch) int {
	points := 0
	if len(b.TimesUs) > 0 {
		points = len(b.Waveforms) / len(b.TimesUs)
	}
	size := 0
	for i := range b.TimesUs {
		size += eventSize(b, i, points)
	}
	return size
}

// requireSplit fails unless the parts cover the batch exactly, in order,
// and each is within the size, or holds one event.
func requireSplit(t *testing.T, whole *api.EventBatch,
	parts []*api.EventBatch, maxBytes int) {
	t.Helper()
	var times []int64
	var labels []uint32
	var text []string
	var waves []float32
	for _, p := range parts {
		assert.Equal(t, whole.ChannelId, p.ChannelId)
		assert.True(t, len(p.TimesUs) == 1 || batchSize(p) <= maxBytes,
			"%d events of about %d bytes", len(p.TimesUs), batchSize(p))
		times = append(times, p.TimesUs...)
		labels = append(labels, p.Labels...)
		text = append(text, p.Text...)
		waves = append(waves, p.Waveforms...)
	}
	assert.Equal(t, whole.TimesUs, times)
	assert.Equal(t, orNil(whole.Labels), orNil(labels))
	assert.Equal(t, orNil(whole.Text), orNil(text))
	assert.Equal(t, orNil(whole.Waveforms), orNil(waves))
}

func TestSplitEventBatch(t *testing.T) {
	const max = 1 << 20
	tests := []struct {
		name      string
		batch     *api.EventBatch
		wantParts int // 0 means only check the invariants
	}{
		{"empty", batchOf(0, -1, 0), 1},
		{"fits", batchOf(1000, -1, 0), 1},
		{"long text", batchOf(100, 40_000, 0), 0},
		{"waveforms", batchOf(500, -1, 2000), 0},
		{"one event over the limit", batchOf(3, 2<<20, 0), 3},
		{"one huge event", batchOf(1, 2<<20, 0), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts := splitEventBatch(tc.batch, max)
			requireSplit(t, tc.batch, parts, max)
			if tc.wantParts > 0 {
				assert.Len(t, parts, tc.wantParts)
			} else {
				assert.Greater(t, len(parts), 1)
			}
		})
	}
}

func TestSplitEventBatch_Estimate(t *testing.T) {
	// Every column counts: 8 time, 8 duration, 4 label, 4 value, text and
	// 2, each channel id and 2, and 4 per waveform sample.
	b := &api.EventBatch{
		TimesUs:     []int64{1, 2},
		DurationsUs: []int64{3, 4},
		Labels:      []uint32{5, 6},
		Values:      []float32{7, 8},
		Text:        []string{"abc", ""},
		Channels: []*api.EventChannelSet{
			{ChannelIds: []string{"a", "bcd"}},
			{},
		},
		Waveforms: []float32{1, 2, 3, 4, 5, 6},
	}
	assert.Equal(t, 8+8+4+4+5+(3+5)+4*3, eventSize(b, 0, 3))
	assert.Equal(t, 8+8+4+4+2+0+4*3, eventSize(b, 1, 3))

	// A limit of the first event alone puts each event in its own part.
	parts := splitEventBatch(b, eventSize(b, 0, 3))
	require.Len(t, parts, 2)
	assert.Equal(t, []int64{2}, parts[1].TimesUs)
	assert.Equal(t, []float32{4, 5, 6}, parts[1].Waveforms)
	assert.Equal(t, []string{""}, parts[1].Text)

	// A limit of both events together keeps them in one.
	total := eventSize(b, 0, 3) + eventSize(b, 1, 3)
	assert.Len(t, splitEventBatch(b, total), 1)
	assert.Len(t, splitEventBatch(b, total-1), 2)
}
