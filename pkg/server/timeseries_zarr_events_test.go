package server

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// eventsStream calls GetTimeseriesEvents and returns every message of the
// stream, and the error that ended it (nil at the end of stream).
func (s *GRPCTestSuite) eventsStream(ctx context.Context,
	req *api.GetTimeseriesEventsRequest,
) ([]*api.GetTimeseriesEventsResponse, error) {
	stream, err := s.grpcClient.GetTimeseriesEvents(ctx, req)
	s.Require().NoError(err)
	var msgs []*api.GetTimeseriesEventsResponse
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return msgs, nil
		}
		if err != nil {
			return msgs, err
		}
		msgs = append(msgs, m)
	}
}

// eventsReq returns a request for a package of the test dataset.
func eventsReq(pkg string, ids ...string) *api.GetTimeseriesEventsRequest {
	return &api.GetTimeseriesEventsRequest{
		DatasetId: zarrDatasetID, PackageId: pkg, ChannelIds: ids,
	}
}

// eventBatchesOf returns the batches of one channel.
func eventBatchesOf(msgs []*api.GetTimeseriesEventsResponse, id string,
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

// requireEventColumns fails unless the batches hold, joined in order,
// exactly the events of the library read: the times shifted by ref, the
// labels widened, the channel indices turned into ids, and a column that
// the read lacks empty. Floats compare bit for bit.
func requireEventColumns(t *testing.T, ref int64, ids []string,
	want tszarr.EventBatch, got []*api.EventBatch) {
	t.Helper()
	var (
		times, durs []int64
		labels      []uint32
		values      []float32
		waves       []float32
		text        []string
		sets        [][]string
	)
	for _, b := range got {
		n := len(b.TimesUs)
		require.NotZero(t, n)
		for _, l := range []int{len(b.DurationsUs), len(b.Labels),
			len(b.Values), len(b.Text), len(b.Channels)} {
			require.True(t, l == 0 || l == n)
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

	require.Len(t, times, len(want.TimesUs))
	for i, tm := range want.TimesUs {
		require.Equal(t, ref+tm, times[i], "time %d", i)
	}
	require.Len(t, durs, len(want.DurationsUs))
	for i := range durs {
		require.Equal(t, want.DurationsUs[i], durs[i], "duration %d", i)
	}
	require.Len(t, labels, len(want.Labels))
	for i := range labels {
		require.Equal(t, uint32(want.Labels[i]), labels[i], "label %d", i)
	}
	requireSamples(t, want.Values, values)
	requireSamples(t, want.Waveforms, waves)
	require.Equal(t, orNil(want.Text), orNil(text))
	require.Len(t, sets, len(want.Channels))
	for i, set := range want.Channels {
		var names []string
		for _, idx := range set {
			names = append(names, ids[idx])
		}
		require.Equal(t, names, orNil(sets[i]), "channel set %d", i)
	}
}

func orNil[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

// eventIDs are the exposed ids of events_all_columns by channel index.
var eventIDs = []string{"raw-0", "raw-1", "raw-2", "raw-3", "raw-4",
	"raw-5", "raw-6", "raw-7", "raw-8", "events"}

func (s *GRPCTestSuite) TestEventsZarrSampleChannels() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e1", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)
	ids := []string{"sineA", "sineB", "noise", "pausedA", "unitA", "marks"}

	msgs, err := s.eventsStream(s.ctx, eventsReq("N:package:e1"))
	s.Require().NoError(err)

	// Both infos come first, in index order.
	s.Require().GreaterOrEqual(len(msgs), 3)
	unit, marks := msgs[0].GetChannel(), msgs[1].GetChannel()
	s.Require().NotNil(unit)
	s.Require().NotNil(marks)
	s.Equal("unitA", unit.Id)
	s.Equal("Unit A", unit.Name)
	s.Equal([]string{"u0", "u1", "u2"}, unit.LabelNames)
	s.Equal(int64(70000), unit.NumEvents)
	s.True(unit.HasLabels)
	s.False(unit.HasDurations || unit.HasValues || unit.HasText ||
		unit.HasChannels || unit.HasWaveforms)
	s.Equal(int32(32), unit.WaveformPoints, "from the waveform mean")
	s.Equal("marks", marks.Id)
	s.Equal(int64(6), marks.NumEvents)
	s.True(marks.HasDurations && marks.HasLabels && marks.HasText &&
		marks.HasChannels)
	s.Equal([]string{"seizure", "spike", "note"}, marks.LabelNames)

	events := b.Events()
	for i, id := range []string{"unitA", "marks"} {
		want := libraryEvents(s.T(), events[i], math.MinInt64,
			math.MaxInt64, false)
		got := eventBatchesOf(msgs, id)
		requireEventColumns(s.T(), ref, ids, want, got)
		for _, batch := range got {
			s.LessOrEqual(len(batch.TimesUs), 16384)
		}
	}
	s.Len(eventBatchesOf(msgs, "unitA"), 5, "70000 events in 16384s")
	s.Len(msgs, 2+5+1)

	// The first channel set of marks is channel 0, which is sineA.
	s.Equal([]string{"sineA"},
		eventBatchesOf(msgs, "marks")[0].Channels[0].ChannelIds)
}

func (s *GRPCTestSuite) TestEventsZarrAllColumnsAndWaveforms() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e2", zarrEventsDir)
	b, ref := localBundle(s.T(), zarrEventsDir)
	ch := b.Events()[0]

	for _, waveforms := range []bool{false, true} {
		req := eventsReq("N:package:e2", "events")
		req.IncludeWaveforms = waveforms
		msgs, err := s.eventsStream(s.ctx, req)
		s.Require().NoError(err)

		s.Require().NotNil(msgs[0].GetChannel())
		s.Equal(int32(8), msgs[0].GetChannel().WaveformPoints)
		s.Equal(int32(2), msgs[0].GetChannel().WaveformEventSample)
		s.True(msgs[0].GetChannel().HasWaveforms)

		want := libraryEvents(s.T(), ch, math.MinInt64, math.MaxInt64,
			waveforms)
		s.Len(want.TimesUs, 24)
		s.Equal(waveforms, len(want.Waveforms) > 0)
		got := eventBatchesOf(msgs, "events")
		requireEventColumns(s.T(), ref, eventIDs, want, got)
		s.Equal(waveforms, len(got[0].Waveforms) > 0,
			"waveforms only when asked for")
		s.Equal([]string{"raw-0", "raw-1", "raw-2", "raw-3", "raw-4",
			"raw-5", "raw-6", "raw-7", "raw-8", "events"},
			got[0].Channels[3].ChannelIds)
	}
}

func (s *GRPCTestSuite) TestEventsZarrBounds() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e3", zarrEventsDir)
	b, ref := localBundle(s.T(), zarrEventsDir)
	ch := b.Events()[0]
	all := libraryEvents(s.T(), ch, math.MinInt64, math.MaxInt64, false)
	lo, hi := all.TimesUs[5], all.TimesUs[19]

	tests := []struct {
		name       string
		start, end *int64
		bs, be     int64
		n          int
	}{
		{"open", nil, nil, math.MinInt64, math.MaxInt64, 24},
		{"start only", i64(ref + lo), nil, lo, math.MaxInt64, 0},
		{"end only", nil, i64(ref + hi), math.MinInt64, hi, 0},
		{"both", i64(ref + lo), i64(ref + hi), lo, hi, 0},
		{"nothing", i64(ref + 10_000_000), nil, 10_000_000,
			math.MaxInt64, 0},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			req := eventsReq("N:package:e3")
			req.StartUs, req.EndUs = tc.start, tc.end
			msgs, err := s.eventsStream(s.ctx, req)
			s.Require().NoError(err)

			want := libraryEvents(s.T(), ch, tc.bs, tc.be, false)
			if tc.name == "nothing" {
				s.Empty(want.TimesUs)
				s.Len(msgs, 1, "the info only")
				return
			}
			s.NotEmpty(want.TimesUs)
			if tc.n > 0 {
				s.Len(want.TimesUs, tc.n)
			} else {
				s.Less(len(want.TimesUs), 24)
			}
			requireEventColumns(s.T(), ref, eventIDs, want,
				eventBatchesOf(msgs, "events"))
		})
	}
}

func (s *GRPCTestSuite) TestEventsZarrUnknownAndContinuousIDsSendErrors() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e4", zarrEventsDir)

	msgs, err := s.eventsStream(s.ctx,
		eventsReq("N:package:e4", "nope", "raw-2", "events"))
	s.Require().NoError(err)

	s.Require().GreaterOrEqual(len(msgs), 4)
	s.Equal("channel nope not found", msgs[0].GetError().Info)
	s.Contains(msgs[1].GetError().Info,
		"channel raw-2 is a continuous channel")
	s.Equal("events", msgs[2].GetChannel().Id)
	s.NotEmpty(eventBatchesOf(msgs, "events"))
}

func (s *GRPCTestSuite) TestEventsLegacyIsFailedPrecondition() {
	env := s.useZarrEnv()
	env.SetAssets("N:package:e5")

	msgs, err := s.eventsStream(s.ctx, eventsReq("N:package:e5"))

	s.Empty(msgs)
	st := s.requireCode(err, codes.FailedPrecondition)
	s.Equal("package N:package:e5 has no ready timeseries-zarr viewer "+
		"asset; event channels need one", st.Message())
	s.Empty(env.LegacyHits(""), "events never use the legacy API")
}

func (s *GRPCTestSuite) TestEventsZarrFailureDoesNotFallBack() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e6", zarrSampleDir)
	env.Bundle("asset-N:package:e6").SetForbidden("zarr.json", true)

	msgs, err := s.eventsStream(s.ctx, eventsReq("N:package:e6"))

	s.Empty(msgs)
	st := s.requireCode(err, codes.Unavailable)
	s.Contains(st.Message(), "asset-N:package:e6")
	s.Empty(env.LegacyHits(""))
}

func (s *GRPCTestSuite) TestEventsZarrCanceledClientEndsTheStream() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:e7", zarrSampleDir)

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stream, err := s.grpcClient.GetTimeseriesEvents(ctx,
		eventsReq("N:package:e7", "unitA"))
	s.Require().NoError(err)
	_, err = stream.Recv() // The info.
	s.Require().NoError(err)
	cancel()
	for err == nil {
		_, err = stream.Recv()
	}
	s.requireCode(err, codes.Canceled)

	// GracefulStop returns when every handler has returned.
	done := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.Fail("the server stream did not end after the client canceled")
	}
}
