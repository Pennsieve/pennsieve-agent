package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func i64(v int64) *int64 { return &v }

// rangeStream calls GetTimeseriesRangeForChannels and returns every message
// of the stream, and the error that ended it (nil at the end of stream).
func (s *GRPCTestSuite) rangeStream(ctx context.Context,
	req *api.GetTimeseriesRangeRequest,
) ([]*api.GetTimeseriesRangeResponse, error) {
	stream, err := s.grpcClient.GetTimeseriesRangeForChannels(ctx, req)
	s.Require().NoError(err)
	var msgs []*api.GetTimeseriesRangeResponse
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

// rangeReq returns a request for a package of the test dataset.
func rangeReq(pkg string, ids ...string) *api.GetTimeseriesRangeRequest {
	return &api.GetTimeseriesRangeRequest{
		DatasetId: zarrDatasetID, PackageId: pkg, ChannelIds: ids,
	}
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

// allSamples returns every sample of a channel by index, as the library
// reads them. The samples between runs are NaN.
func allSamples(t *testing.T, ch *tszarr.ContinuousChannel) []float32 {
	t.Helper()
	end, err := ch.EndUs(context.Background())
	require.NoError(t, err)
	vals := make([]float32, ch.NumSamples)
	for p, err := range ch.Read(context.Background(), ch.OffsetUs, end,
		nil) {
		require.NoError(t, err)
		copy(vals[p.First:], p.Values)
	}
	return vals
}

// requireSamples fails unless the values match the want bit for bit.
func requireSamples(t *testing.T, want, got []float32) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, math.Float32bits(want[i]),
			math.Float32bits(got[i]), "sample %d", i)
	}
}

// writeFillBundle writes a bundle of one continuous channel at 1000 Hz with
// n samples, none of them stored: every sample is the fill value of the
// array, which is a number or "NaN". It has no reference time. The channel
// id is "big".
func writeFillBundle(t *testing.T, n int64, fill any) string {
	t.Helper()
	root := map[string]any{
		"zarr_format": 3,
		"node_type":   "group",
		"attributes":  map[string]any{"tsz": map[string]any{"version": "1.0"}},
		"consolidated_metadata": map[string]any{
			"kind":            "inline",
			"must_understand": false,
			"metadata": map[string]any{
				"0": map[string]any{
					"zarr_format": 3,
					"node_type":   "group",
					"attributes": map[string]any{"tsz": map[string]any{
						"kind": "continuous", "name": "Big", "id": "big",
						"rate_hz": 1000.0, "offset_us": 0, "unit": "uV",
					}},
					"consolidated_metadata": map[string]any{
						"kind": "inline", "must_understand": false,
						"metadata": map[string]any{},
					},
				},
				"0/raw": map[string]any{
					"zarr_format": 3,
					"node_type":   "array",
					"shape":       []int64{n},
					"data_type":   "float32",
					"chunk_grid": map[string]any{
						"name": "regular",
						"configuration": map[string]any{
							"chunk_shape": []int{65536},
						},
					},
					"chunk_key_encoding": map[string]any{
						"name": "default",
						"configuration": map[string]any{
							"separator": "/",
						},
					},
					"fill_value": fill,
					"codecs": []any{map[string]any{
						"name": "bytes",
						"configuration": map[string]any{
							"endian": "little",
						},
					}},
					"attributes":           map[string]any{},
					"dimension_names":      []string{"time"},
					"storage_transformers": []any{},
				},
			},
		},
	}
	raw, err := json.Marshal(root)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "zarr.json"), raw,
		0o644))
	return dir
}

func (s *GRPCTestSuite) TestRangeZarrWindowReturnsLibrarySamples() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g1", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)
	vals := allSamples(s.T(), b.Continuous()[0])

	tests := []struct {
		name                 string
		start, end           int64 // relative to the reference
		first, last          int   // sample indices, inclusive
		wantStart, wantEndUs int64
	}{
		{
			// 2,500,500 us falls between samples 2500 and 2501.
			name: "inside", start: 2_500_500, end: 3_000_000,
			first: 2501, last: 2999,
			wantStart: 2_501_000, wantEndUs: 2_999_000,
		},
		{
			name: "past the end", start: 29_000_000, end: 90_000_000,
			first: 29000, last: 29999,
			wantStart: 29_000_000, wantEndUs: 29_999_000,
		},
		{
			name: "before the start", start: -5_000_000, end: 3_000,
			first: 0, last: 2, wantStart: 0, wantEndUs: 2_000,
		},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			req := rangeReq("N:package:g1", "sineA")
			req.StartUs, req.EndUs = i64(ref+tc.start), i64(ref+tc.end)

			msgs, err := s.rangeStream(s.ctx, req)
			s.Require().NoError(err)

			s.Require().Len(msgs, 2)
			info := msgs[0]
			s.Equal(api.GetTimeseriesRangeResponse_CHANNEL_INFO, info.Type)
			s.Equal("sineA", info.GetChannel().ChannelId)
			s.Equal("Sine A", info.GetChannel().Name)
			s.Equal("uV", info.GetChannel().Unit)
			s.Equal(float32(1000), info.GetChannel().Rate)
			s.Equal(1000.0, info.GetChannel().RateHz)
			d := msgs[1].GetData()
			s.Require().NotNil(d)
			s.Equal(api.GetTimeseriesRangeResponse_RANGE_DATA,
				msgs[1].Type)
			s.Equal(uint64(ref+tc.wantStart), d.Start)
			s.Equal(uint64(ref+tc.wantEndUs), d.End)
			s.Equal("sineA", d.ChannelId)
			s.Equal(float32(1000), d.Rate)
			s.Equal(1000.0, d.RateHz)
			requireSamples(s.T(), vals[tc.first:tc.last+1], d.Data)
		})
	}
}

func (s *GRPCTestSuite) TestRangeZarrOldClientFloatFields() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g2", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)
	vals := allSamples(s.T(), b.Continuous()[1]) // sineB, from 2 s

	// An old client sends seconds from the start of the channel as
	// floats. The window is [3 s, 4 s) of the recording, which is
	// samples 1000 to 1999 of a channel that starts at 2 s.
	req := rangeReq("N:package:g2", "sineB")
	req.RelativeTime, req.StartTime, req.EndTime = true, 1, 2
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	data := rangeData(msgs)
	s.Require().Len(data, 1)
	s.Equal(uint64(ref+3_000_000), data[0].Start)
	s.Equal(uint64(ref+3_999_000), data[0].End)
	requireSamples(s.T(), vals[1000:2000], data[0].Data)

	// An integer field wins over the float field next to it.
	req.StartUs = i64(1_500_000)
	msgs, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	data = rangeData(msgs)
	s.Require().Len(data, 1)
	s.Equal(uint64(ref+3_500_000), data[0].Start)
	requireSamples(s.T(), vals[1500:2000], data[0].Data)
}

func (s *GRPCTestSuite) TestRangeZarrRelativeCountsFromEarliestChannel() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g3", zarrSampleDir)
	b, ref := localBundle(s.T(), zarrSampleDir)
	a, bb := allSamples(s.T(), b.Continuous()[0]),
		allSamples(s.T(), b.Continuous()[1])

	// Sine A starts at 0 and Sine B at 2 s, so 2 s from the earliest
	// start is the first sample of Sine B and the 2001st of Sine A.
	req := rangeReq("N:package:g3", "sineB", "sineA")
	req.RelativeTime = true
	req.StartUs, req.EndUs = i64(2_000_000), i64(2_003_000)
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	s.Len(msgs, 4, "2 infos and 2 data")
	data := rangeData(msgs)
	s.Require().Len(data, 2)
	s.Equal("sineB", data[0].ChannelId)
	s.Equal(uint64(ref+2_000_000), data[0].Start)
	requireSamples(s.T(), bb[:3], data[0].Data)
	s.Equal("sineA", data[1].ChannelId)
	s.Equal(uint64(ref+2_000_000), data[1].Start)
	requireSamples(s.T(), a[2000:2003], data[1].Data)

	// Only Sine B: its own start is the zero.
	req = rangeReq("N:package:g3", "sineB")
	req.RelativeTime = true
	req.StartUs, req.EndUs = i64(0), i64(3_000)
	msgs, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	data = rangeData(msgs)
	s.Require().Len(data, 1)
	s.Equal(uint64(ref+2_000_000), data[0].Start)
	requireSamples(s.T(), bb[:3], data[0].Data)
}

func (s *GRPCTestSuite) TestRangeZarrRunsAreSeparateSequences() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g4", zarrRunsDir)
	b, _ := localBundle(s.T(), zarrRunsDir)
	vals := allSamples(s.T(), b.Continuous()[0])

	// The bundle has no reference time, and these windows are exact in
	// a float32, so an old client can ask for them too.
	req := rangeReq("N:package:g4")
	req.StartUs, req.EndUs = i64(0), i64(5_000_000)
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	data := rangeData(msgs)
	s.Require().Len(data, 3, "one per run, nothing for the gaps")
	want := []struct {
		first, last int
		start, end  uint64
	}{
		{0, 1499, 0, 1_499_000},
		{2200, 3199, 2_200_400, 3_199_400},
		{3200, 3999, 3_200_450, 3_999_450},
	}
	for i, w := range want {
		s.Equal(w.start, data[i].Start, "start %d", i)
		s.Equal(w.end, data[i].End, "end %d", i)
		requireSamples(s.T(), vals[w.first:w.last+1], data[i].Data)
	}

	// A window with the float fields, from inside run 2 to inside run 3.
	req = rangeReq("N:package:g4", "continuous_runs")
	req.StartTime, req.EndTime = 2_700_000, 3_500_000
	msgs, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	data = rangeData(msgs)
	s.Require().Len(data, 2)
	s.Equal(uint64(2_700_400), data[0].Start)
	requireSamples(s.T(), vals[2700:3200], data[0].Data)
	s.Equal(uint64(3_499_450), data[1].End)
	requireSamples(s.T(), vals[3200:3500], data[1].Data)
}

func (s *GRPCTestSuite) TestRangeZarrUnknownAndEventIDsSendErrors() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g5", zarrSampleDir)
	_, ref := localBundle(s.T(), zarrSampleDir)

	req := rangeReq("N:package:g5", "nope", "unitA", "sineA")
	req.StartUs, req.EndUs = i64(ref), i64(ref+4_000)
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err, "the stream goes on")

	s.Require().Len(msgs, 4)
	s.Equal(api.GetTimeseriesRangeResponse_ERROR, msgs[0].Type)
	s.Contains(msgs[0].GetError().Info, "nope")
	s.Equal(api.GetTimeseriesRangeResponse_ERROR, msgs[1].Type)
	s.Contains(msgs[1].GetError().Info, "unitA")
	s.Contains(msgs[1].GetError().Info, "GetTimeseriesEvents")
	s.Equal(api.GetTimeseriesRangeResponse_CHANNEL_INFO, msgs[2].Type)
	s.Equal(api.GetTimeseriesRangeResponse_RANGE_DATA, msgs[3].Type)
	s.Len(msgs[3].GetData().Data, 4)
}

func (s *GRPCTestSuite) TestRangeZarrNaNInsideARunStaysInData() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g6", writeFillBundle(s.T(), 100, "NaN"))

	req := rangeReq("N:package:g6", "big")
	req.StartUs, req.EndUs = i64(0), i64(1_000_000)
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	data := rangeData(msgs)
	s.Require().Len(data, 1)
	s.Equal(uint64(0), data[0].Start)
	s.Equal(uint64(99_000), data[0].End)
	s.Require().Len(data[0].Data, 100)
	for _, v := range data[0].Data {
		s.True(math.IsNaN(float64(v)))
	}
}

func (s *GRPCTestSuite) TestRangeZarrLargeWindowSplitsMessages() {
	env := s.useZarrEnv()
	const n = 2*(1<<19) + 1000
	env.MapPackage("N:package:g7", writeFillBundle(s.T(), n, 1.5))

	req := rangeReq("N:package:g7")
	req.StartUs, req.EndUs = i64(0), i64(n*1000)
	// The client gets the default receive limit of 4 MiB, so a message
	// that is too large fails the call.
	msgs, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	data := rangeData(msgs)
	s.Require().Len(data, 3)
	sizes := []int{1 << 19, 1 << 19, 1000}
	next := uint64(0)
	for i, d := range data {
		s.Len(d.Data, sizes[i], "message %d", i)
		s.Equal(next*1000, d.Start, "start %d", i)
		s.Equal((next+uint64(sizes[i])-1)*1000, d.End, "end %d", i)
		next += uint64(sizes[i])
		s.Less(proto.Size(msgs[1+i]), 4<<20, "message %d", i)
		for _, v := range d.Data {
			s.Require().Equal(float32(1.5), v)
		}
	}
}

func (s *GRPCTestSuite) TestRangeZarrCanceledClientEndsTheStream() {
	env := s.useZarrEnv()
	const n = 8 * (1 << 19)
	env.MapPackage("N:package:g8", writeFillBundle(s.T(), n, 1.5))

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	req := rangeReq("N:package:g8")
	req.StartUs, req.EndUs = i64(0), i64(n*1000)
	stream, err := s.grpcClient.GetTimeseriesRangeForChannels(ctx, req)
	s.Require().NoError(err)
	for i := 0; i < 2; i++ { // The info, and the first block.
		_, err := stream.Recv()
		s.Require().NoError(err)
	}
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

func (s *GRPCTestSuite) TestRangeZarrFailureDoesNotFallBack() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g9", zarrSampleDir)
	env.SetLegacyChannels("N:package:g9", legacyChannelsFor()...)
	env.Bundle("asset-N:package:g9").SetForbidden("zarr.json", true)

	msgs, err := s.rangeStream(s.ctx, rangeReq("N:package:g9"))

	s.Empty(msgs)
	st := s.requireCode(err, codes.Unavailable)
	s.Contains(st.Message(), "asset-N:package:g9")
	s.Empty(env.LegacyHits(""), "a zarr asset never falls back")
}

func (s *GRPCTestSuite) TestRangeZarrRefreshSkipsMemo() {
	env := s.useZarrEnv()
	env.MapPackage("N:package:g10", zarrSampleDir)
	_, ref := localBundle(s.T(), zarrSampleDir)
	req := rangeReq("N:package:g10", "sineA")
	req.StartUs, req.EndUs = i64(ref), i64(ref+1000)

	_, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	_, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	s.Equal(1, env.ListCalls(), "the second call is served by the memo")

	req.Refresh = true
	_, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)
	s.Equal(2, env.ListCalls())
}

func (s *GRPCTestSuite) TestRangeLegacyGetsIntegerMicroseconds() {
	env := s.useZarrEnv()
	env.SetAssets("N:package:l10")
	env.SetLegacyChannels("N:package:l10", legacyChannelsFor()...)

	// An absolute time that a float32 cannot hold.
	req := rangeReq("N:package:l10", "N:channel:1")
	req.StartUs = i64(1_700_000_000_123_456)
	req.EndUs = i64(1_700_000_001_000_001)
	_, err := s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	// Relative microseconds count from the start of channel 1.
	req = rangeReq("N:package:l10", "N:channel:1")
	req.RelativeTime = true
	req.StartUs, req.EndUs = i64(500), i64(1000)
	_, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	// The float fields keep working.
	req = rangeReq("N:package:l10", "N:channel:1")
	req.StartTime, req.EndTime = 2_000_000, 3_000_000
	_, err = s.rangeStream(s.ctx, req)
	s.Require().NoError(err)

	hits := env.LegacyHits("range")
	s.Require().Len(hits, 3)
	s.Equal("1700000000123456", hits[0].Query.Get("start"))
	s.Equal("1700000001000001", hits[0].Query.Get("end"))
	s.Equal("1000500", hits[1].Query.Get("start"))
	s.Equal("1001000", hits[1].Query.Get("end"))
	s.Equal("2000000", hits[2].Query.Get("start"))
	s.Equal("3000000", hits[2].Query.Get("end"))
}

func TestLegacyRangeWindow(t *testing.T) {
	tests := []struct {
		name       string
		req        *api.GetTimeseriesRangeRequest
		min        int
		start, end uint64
	}{
		{"float absolute",
			&api.GetTimeseriesRangeRequest{StartTime: 5, EndTime: 9},
			0, 5, 9},
		{"float relative",
			&api.GetTimeseriesRangeRequest{StartTime: 1.5, EndTime: 2,
				RelativeTime: true},
			100, 1_500_100, 2_000_100},
		{"integer absolute wins",
			&api.GetTimeseriesRangeRequest{StartTime: 5, EndTime: 9,
				StartUs: i64(40), EndUs: i64(50)},
			100, 40, 50},
		{"integer relative wins",
			&api.GetTimeseriesRangeRequest{StartTime: 5, EndTime: 9,
				RelativeTime: true, StartUs: i64(40), EndUs: i64(50)},
			100, 140, 150},
		{"one of each",
			&api.GetTimeseriesRangeRequest{EndTime: 9, StartUs: i64(40)},
			100, 40, 9},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, e := legacyRangeWindow(tc.req, tc.min)
			require.Equal(t, tc.start, s)
			require.Equal(t, tc.end, e)
		})
	}
}
