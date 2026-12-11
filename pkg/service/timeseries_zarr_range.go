package service

import (
	"context"
	"fmt"
	"math"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
)

// zarrRangeMaxSamples is the most samples in one RANGE_DATA message. A
// message of that many float32 values is 2 MiB, under the 4 MiB limit of a
// gRPC message.
const zarrRangeMaxSamples = 1 << 19

func (s *timeseriesZarrService) StreamRange(ctx context.Context,
	asset *ZarrAsset, req *api.GetTimeseriesRangeRequest,
	send func(*api.GetTimeseriesRangeResponse) error) error {
	v, err := s.Open(ctx, asset)
	if err != nil {
		return err
	}
	return v.streamRange(ctx, req, send)
}

// streamRange sends the CHANNEL_INFO of every requested channel, and then
// the samples of the window of each of them, one channel after the other.
func (v *bundleView) streamRange(ctx context.Context,
	req *api.GetTimeseriesRangeRequest,
	send func(*api.GetTimeseriesRangeResponse) error) error {
	chans, err := v.rangeChannels(req.ChannelIds, send)
	if err != nil {
		return err
	}
	if len(chans) == 0 {
		return nil
	}

	// The earliest start of the channels, as the channel list reports it,
	// is the zero of a relative window.
	var minStart int64
	for i, ch := range chans {
		start := v.toAbs(ch.OffsetUs)
		if i == 0 || start < minStart {
			minStart = start
		}
		err := send(&api.GetTimeseriesRangeResponse{
			Type: api.GetTimeseriesRangeResponse_CHANNEL_INFO,
			MessageData: &api.GetTimeseriesRangeResponse_Channel{
				Channel: &api.GetTimeseriesRangeResponse_ChannelInfo{
					ChannelId: v.idOf(ch.Index),
					Name:      ch.Name,
					Unit:      ch.Unit,
					Rate:      float32(ch.RateHz),
					RateHz:    ch.RateHz,
				},
			},
		})
		if err != nil {
			return err
		}
	}

	startAbs, endAbs := rangeWindow(req, minStart)
	start, end := v.toBundle(startAbs), v.toBundle(endAbs)
	if end <= start {
		return nil
	}
	for _, ch := range chans {
		if err := v.streamChannel(ctx, ch, start, end, send); err != nil {
			return err
		}
	}
	return nil
}

// rangeChannels resolves the requested ids to continuous channels. An empty
// list selects every continuous channel. An id that is unknown, or that
// names an event channel, sends an ERROR message and is left out. A repeated
// id counts once.
func (v *bundleView) rangeChannels(ids []string,
	send func(*api.GetTimeseriesRangeResponse) error,
) ([]*tszarr.ContinuousChannel, error) {
	if len(ids) == 0 {
		return v.bundle.Continuous(), nil
	}
	var out []*tszarr.ContinuousChannel
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var msg string
		switch ch := v.byID[id].(type) {
		case *tszarr.ContinuousChannel:
			out = append(out, ch)
			continue
		case *tszarr.EventChannel:
			msg = fmt.Sprintf("channel %s is an event channel: "+
				"use GetTimeseriesEvents", id)
		default:
			msg = fmt.Sprintf("channel %s not found", id)
		}
		err := send(&api.GetTimeseriesRangeResponse{
			Type: api.GetTimeseriesRangeResponse_ERROR,
			MessageData: &api.GetTimeseriesRangeResponse_Error{
				Error: &api.GetTimeseriesRangeResponse_ErrorData{Info: msg},
			},
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// rangeWindow returns the window of the request in absolute microseconds.
// start_us and end_us win over the float fields. With relative_time the
// float fields are seconds and the integer fields microseconds, and both
// count from zero, the earliest start of the channels.
func rangeWindow(req *api.GetTimeseriesRangeRequest, zero int64,
) (start, end int64) {
	pick := func(us *int64, f float32) int64 {
		switch {
		case us != nil && req.RelativeTime:
			return zero + *us
		case us != nil:
			return *us
		case req.RelativeTime:
			return zero + int64(math.Round(float64(f)*1e6))
		default:
			return int64(math.Round(float64(f)))
		}
	}
	return pick(req.StartUs, req.StartTime), pick(req.EndUs, req.EndTime)
}

// streamChannel sends the samples of one channel in the bundle window
// [start, end) as RANGE_DATA messages. Every message holds samples of one
// run: the samples between two runs are placeholders and are not sent,
// while a NaN inside a run is data and stays.
func (v *bundleView) streamChannel(ctx context.Context,
	ch *tszarr.ContinuousChannel, start, end int64,
	send func(*api.GetTimeseriesRangeResponse) error) error {
	runs, err := ch.Runs(ctx)
	if err != nil {
		return openError(v.asset.ID, err)
	}
	id := v.idOf(ch.Index)
	opts := &tszarr.SampleReadOptions{MaxSamples: zarrRangeMaxSamples}
	// The pieces come in time order, and so do the runs, so one forward
	// pass over the runs places every piece.
	next := 0
	for piece, err := range ch.Read(ctx, start, end, opts) {
		if err != nil {
			return openError(v.asset.ID, err)
		}
		for next < len(runs) &&
			runs[next].FirstSample+runs[next].NumSamples <= piece.First {
			next++
		}
		if runs != nil && (next == len(runs) ||
			runs[next].FirstSample > piece.First) {
			continue // Between two runs.
		}

		// The first and the last piece can reach outside the window.
		lo, hi := 0, len(piece.Values)
		for lo < hi && piece.TimeUs(lo) < float64(start) {
			lo++
		}
		for hi > lo && piece.TimeUs(hi-1) >= float64(end) {
			hi--
		}
		if lo == hi {
			continue
		}

		first, last := v.abs(piece.TimeUs(lo)), v.abs(piece.TimeUs(hi-1))
		if err := v.checkTimes(ch.Info(), first, last); err != nil {
			return err
		}
		err := send(&api.GetTimeseriesRangeResponse{
			Type: api.GetTimeseriesRangeResponse_RANGE_DATA,
			MessageData: &api.GetTimeseriesRangeResponse_Data{
				Data: &api.GetTimeseriesRangeResponse_RangeData{
					Start:     uint64(first),
					End:       uint64(last),
					Rate:      float32(ch.RateHz),
					RateHz:    ch.RateHz,
					ChannelId: id,
					Data:      piece.Values[lo:hi],
				},
			},
		})
		if err != nil {
			return err
		}
	}
	return nil
}
