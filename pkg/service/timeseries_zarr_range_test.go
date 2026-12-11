package service

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func i64(v int64) *int64 { return &v }

// collectRange runs streamRange and returns the messages it sent.
func collectRange(t *testing.T, v *bundleView,
	req *api.GetTimeseriesRangeRequest,
) ([]*api.GetTimeseriesRangeResponse, error) {
	t.Helper()
	var msgs []*api.GetTimeseriesRangeResponse
	err := v.streamRange(context.Background(), req,
		func(m *api.GetTimeseriesRangeResponse) error {
			msgs = append(msgs, m)
			return nil
		})
	return msgs, err
}

// rangeData returns the RANGE_DATA messages of the list.
func rangeData(msgs []*api.GetTimeseriesRangeResponse,
) []*api.GetTimeseriesRangeResponse_RangeData {
	var out []*api.GetTimeseriesRangeResponse_RangeData
	for _, m := range msgs {
		if m.Type == api.GetTimeseriesRangeResponse_RANGE_DATA {
			out = append(out, m.GetData())
		}
	}
	return out
}

// runsSamples returns every sample of the one channel of continuous_runs by
// index, read by the library. The samples of the gaps are NaN.
func runsSamples(t *testing.T, v *bundleView) []float32 {
	t.Helper()
	ch := v.bundle.Continuous()[0]
	vals := make([]float32, ch.NumSamples)
	for p, err := range ch.Read(context.Background(), 0, 5_000_000,
		nil) {
		require.NoError(t, err)
		copy(vals[p.First:], p.Values)
	}
	return vals
}

// wantData is an expected RANGE_DATA message of continuous_runs: the
// samples first to last (an inclusive index range) and the times of the
// first and the last of them.
type wantData struct {
	first, last    int64
	startUs, endUs uint64
}

func TestStreamRange_RunsAreSeparateSequences(t *testing.T) {
	v := openLocalView(t, zarrRunsDir)
	vals := runsSamples(t, v)

	tests := []struct {
		name       string
		start, end int64
		want       []wantData
	}{
		{
			// The gaps send nothing, and each run starts at its own time.
			name: "whole channel", start: 0, end: 5_000_000,
			want: []wantData{
				{first: 0, last: 1499, startUs: 0, endUs: 1_499_000},
				{first: 2200, last: 3199, startUs: 2_200_400,
					endUs: 3_199_400},
				{first: 3200, last: 3999, startUs: 3_200_450,
					endUs: 3_999_450},
			},
		},
		{
			// The start falls inside run 2, which drops the samples
			// before it. The end falls inside run 3, which drops the
			// samples at and after it.
			name: "inside runs", start: 2_700_000, end: 3_500_000,
			want: []wantData{
				{first: 2700, last: 3199, startUs: 2_700_400,
					endUs: 3_199_400},
				{first: 3200, last: 3499, startUs: 3_200_450,
					endUs: 3_499_450},
			},
		},
		{
			// A window that starts in the gap before run 2.
			name: "starts in a gap", start: 1_600_000, end: 2_500_000,
			want: []wantData{
				{first: 2200, last: 2499, startUs: 2_200_400,
					endUs: 2_499_400},
			},
		},
		{
			// A sample at exactly the end is outside the window.
			name: "end on a sample", start: 1_000_000, end: 1_300_000,
			want: []wantData{
				{first: 1000, last: 1299, startUs: 1_000_000,
					endUs: 1_299_000},
			},
		},
		{
			name: "only gap", start: 1_600_000, end: 2_000_000,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
				StartUs: i64(tc.start), EndUs: i64(tc.end),
			})
			require.NoError(t, err)

			require.Equal(t, api.GetTimeseriesRangeResponse_CHANNEL_INFO,
				msgs[0].Type)
			info := msgs[0].GetChannel()
			assert.Equal(t, "continuous_runs", info.ChannelId)
			assert.Equal(t, float32(1000), info.Rate)
			assert.Equal(t, 1000.0, info.RateHz)
			assert.Equal(t, "uV", info.Unit)

			data := rangeData(msgs)
			require.Len(t, data, len(tc.want))
			require.Len(t, msgs, 1+len(tc.want), "no other message")
			for i, w := range tc.want {
				d := data[i]
				assert.Equal(t, w.startUs, d.Start, "start %d", i)
				assert.Equal(t, w.endUs, d.End, "end %d", i)
				assert.Equal(t, "continuous_runs", d.ChannelId)
				assert.Equal(t, float32(1000), d.Rate)
				assert.Equal(t, 1000.0, d.RateHz)
				want := vals[w.first : w.last+1]
				require.Len(t, d.Data, len(want), "samples %d", i)
				for k := range want {
					require.Equal(t, math.Float32bits(want[k]),
						math.Float32bits(d.Data[k]), "sample %d of %d",
						k, i)
				}
			}
		})
	}
}

func TestStreamRange_ReferenceTimeIsAdded(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)
	ref := v.referenceUs
	require.NotZero(t, ref)

	msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
		ChannelIds: []string{"raw-1"},
		StartUs:    i64(ref + 10_500), EndUs: i64(ref + 20_000),
	})
	require.NoError(t, err)

	data := rangeData(msgs)
	require.Len(t, data, 1)
	// Samples 11 to 19 (1000 Hz, from the reference).
	assert.Equal(t, uint64(ref+11_000), data[0].Start)
	assert.Equal(t, uint64(ref+19_000), data[0].End)
	assert.Len(t, data[0].Data, 9)
}

func TestStreamRange_UnknownAndEventIDsSendErrors(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
		ChannelIds: []string{"nope", "events", "raw-0", "raw-0"},
		StartUs:    i64(v.referenceUs), EndUs: i64(v.referenceUs + 3_000),
	})
	require.NoError(t, err)

	require.Len(t, msgs, 4, "2 errors, 1 info, 1 data; a repeat counts once")
	assert.Equal(t, api.GetTimeseriesRangeResponse_ERROR, msgs[0].Type)
	assert.Contains(t, msgs[0].GetError().Info, "nope")
	assert.Equal(t, api.GetTimeseriesRangeResponse_ERROR, msgs[1].Type)
	assert.Contains(t, msgs[1].GetError().Info, "events")
	assert.Contains(t, msgs[1].GetError().Info, "GetTimeseriesEvents")
	assert.Equal(t, api.GetTimeseriesRangeResponse_CHANNEL_INFO,
		msgs[2].Type)
	assert.Equal(t, "raw-0", msgs[2].GetChannel().ChannelId)
	assert.Equal(t, api.GetTimeseriesRangeResponse_RANGE_DATA, msgs[3].Type)
	assert.Len(t, msgs[3].GetData().Data, 3)
}

func TestStreamRange_NoChannelsMeansEveryContinuousChannel(t *testing.T) {
	v := openLocalView(t, zarrEventsDir)

	msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
		StartUs: i64(v.referenceUs), EndUs: i64(v.referenceUs + 2_000),
	})
	require.NoError(t, err)

	// 9 continuous channels: all infos first, then the data in index
	// order. The event channel is not among them.
	require.Len(t, msgs, 18)
	for i := 0; i < 9; i++ {
		assert.Equal(t, api.GetTimeseriesRangeResponse_CHANNEL_INFO,
			msgs[i].Type)
		assert.Equal(t, v.idOf(i), msgs[i].GetChannel().ChannelId)
		d := msgs[9+i].GetData()
		require.NotNil(t, d)
		assert.Equal(t, v.idOf(i), d.ChannelId)
		assert.Len(t, d.Data, 2)
	}
}

func TestStreamRange_EmptyWindowSendsOnlyInfo(t *testing.T) {
	v := openLocalView(t, zarrRunsDir)

	// An unset window is [0, 0).
	msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{})
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, api.GetTimeseriesRangeResponse_CHANNEL_INFO,
		msgs[0].Type)

	msgs, err = collectRange(t, v, &api.GetTimeseriesRangeRequest{
		StartUs: i64(2_000_000), EndUs: i64(1_000_000),
	})
	require.NoError(t, err)
	assert.Len(t, msgs, 1)
}

func TestStreamRange_RelativeCountsFromEarliestStart(t *testing.T) {
	// Make raw-1 start 2 s after raw-0.
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["1"]["offset_us"] = 2_000_000
	})
	v := openLocalView(t, dir)
	ref := v.referenceUs

	// Only raw-1 is asked for, so its start is the zero.
	msgs, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
		ChannelIds: []string{"raw-1"}, RelativeTime: true,
		StartUs: i64(5_000), EndUs: i64(8_000),
	})
	require.NoError(t, err)
	data := rangeData(msgs)
	require.Len(t, data, 1)
	assert.Equal(t, uint64(ref+2_005_000), data[0].Start)
	assert.Equal(t, uint64(ref+2_007_000), data[0].End)

	// With raw-0 too, the zero is the start of raw-0, 2 s earlier. Its 64
	// samples end long before the window, so only raw-1 sends data.
	msgs, err = collectRange(t, v, &api.GetTimeseriesRangeRequest{
		ChannelIds: []string{"raw-1", "raw-0"}, RelativeTime: true,
		StartUs: i64(2_005_000), EndUs: i64(2_008_000),
	})
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	data = rangeData(msgs)
	require.Len(t, data, 1)
	assert.Equal(t, "raw-1", data[0].ChannelId)
	assert.Equal(t, uint64(ref+2_005_000), data[0].Start)
	assert.Equal(t, uint64(ref+2_007_000), data[0].End)
}

func TestRangeWindow(t *testing.T) {
	tests := []struct {
		name       string
		req        *api.GetTimeseriesRangeRequest
		wantStart  int64
		wantEnd    int64
		zeroOfTest int64
	}{
		{
			name: "float fields, absolute",
			req: &api.GetTimeseriesRangeRequest{
				StartTime: 1000, EndTime: 2500},
			wantStart: 1000, wantEnd: 2500,
		},
		{
			name: "float fields, relative seconds",
			req: &api.GetTimeseriesRangeRequest{
				StartTime: 1.5, EndTime: 3, RelativeTime: true},
			zeroOfTest: 7_000_000,
			wantStart:  8_500_000, wantEnd: 10_000_000,
		},
		{
			name: "integer fields win, absolute",
			req: &api.GetTimeseriesRangeRequest{
				StartTime: 1, EndTime: 2,
				StartUs: i64(1_700_000_000_123_456),
				EndUs:   i64(1_700_000_001_000_001),
			},
			wantStart: 1_700_000_000_123_456,
			wantEnd:   1_700_000_001_000_001,
		},
		{
			name: "integer fields win, relative microseconds",
			req: &api.GetTimeseriesRangeRequest{
				StartTime: 1, EndTime: 2, RelativeTime: true,
				StartUs: i64(250), EndUs: i64(900),
			},
			zeroOfTest: 7_000_000,
			wantStart:  7_000_250, wantEnd: 7_000_900,
		},
		{
			name: "one integer field, one float field",
			req: &api.GetTimeseriesRangeRequest{
				EndTime: 4, RelativeTime: true, StartUs: i64(10),
			},
			zeroOfTest: 100,
			wantStart:  110, wantEnd: 4_000_100,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, e := rangeWindow(tc.req, tc.zeroOfTest)
			assert.Equal(t, tc.wantStart, s)
			assert.Equal(t, tc.wantEnd, e)
		})
	}
}

func TestStreamRange_SendErrorStopsTheStream(t *testing.T) {
	v := openLocalView(t, zarrRunsDir)
	boom := errors.New("client gone")

	calls := 0
	err := v.streamRange(context.Background(),
		&api.GetTimeseriesRangeRequest{
			StartUs: i64(0), EndUs: i64(5_000_000),
		},
		func(*api.GetTimeseriesRangeResponse) error {
			calls++
			if calls == 2 { // The first data message.
				return boom
			}
			return nil
		})

	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 2, calls)
}

func TestStreamRange_CanceledContext(t *testing.T) {
	v := openLocalView(t, zarrRunsDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := v.streamRange(ctx, &api.GetTimeseriesRangeRequest{
		StartUs: i64(0), EndUs: i64(5_000_000),
	}, func(*api.GetTimeseriesRangeResponse) error { return nil })

	st, ok := status.FromError(err)
	require.True(t, ok, "not a status: %v", err)
	assert.Equal(t, codes.Canceled, st.Code())
}

func TestStreamRange_NegativeAbsoluteTimeFails(t *testing.T) {
	dir := editedEventsBundle(t, func(tsz map[string]map[string]any) {
		tsz["2"]["offset_us"] = -5_000_000
	})
	require.NoError(t, os.Remove(filepath.Join(dir, "recording.json")))
	v := openLocalView(t, dir)

	_, err := collectRange(t, v, &api.GetTimeseriesRangeRequest{
		ChannelIds: []string{"raw-2"},
		StartUs:    i64(-5_000_000), EndUs: i64(-4_990_000),
	})

	st, ok := status.FromError(err)
	require.True(t, ok, "not a status: %v", err)
	assert.Equal(t, codes.FailedPrecondition, st.Code())
	assert.Contains(t, st.Message(), "raw-2")
}
