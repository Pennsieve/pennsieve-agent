package service

import (
	"context"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	channelKindContinuous = "continuous"
	channelKindEvent      = "event"
)

func (s *timeseriesZarrService) Channels(ctx context.Context,
	asset *ZarrAsset, includeEvents bool) ([]*api.TimeseriesChannel, error) {
	v, err := s.Open(ctx, asset)
	if err != nil {
		return nil, err
	}
	return v.channels(ctx, includeEvents)
}

// channels lists the channels of the bundle in index order. The channels of
// the legacy API always have a start and an end, so a time that is below 0
// after the reference is added cannot be reported and fails the call.
func (v *bundleView) channels(ctx context.Context, includeEvents bool,
) ([]*api.TimeseriesChannel, error) {
	var out []*api.TimeseriesChannel
	for _, ch := range v.bundle.Channels() {
		var (
			c   *api.TimeseriesChannel
			err error
		)
		switch ch := ch.(type) {
		case *tszarr.ContinuousChannel:
			c, err = v.continuousChannel(ctx, ch)
		case *tszarr.EventChannel:
			if !includeEvents {
				continue
			}
			c, err = v.eventChannel(ctx, ch)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func (v *bundleView) continuousChannel(ctx context.Context,
	ch *tszarr.ContinuousChannel) (*api.TimeseriesChannel, error) {
	end, err := ch.EndUs(ctx)
	if err != nil {
		return nil, openError(v.asset.ID, err)
	}
	start, stop := v.toAbs(ch.OffsetUs), v.toAbs(end)
	if err := v.checkTimes(ch.Info(), start, stop); err != nil {
		return nil, err
	}
	return &api.TimeseriesChannel{
		Id:        v.idOf(ch.Index),
		Name:      ch.Name,
		StartTime: uint64(start),
		EndTime:   uint64(stop),
		Unit:      ch.Unit,
		Rate:      float32(ch.RateHz),
		Kind:      channelKindContinuous,
		RateHz:    ch.RateHz,
	}, nil
}

func (v *bundleView) eventChannel(ctx context.Context,
	ch *tszarr.EventChannel) (*api.TimeseriesChannel, error) {
	c := &api.TimeseriesChannel{
		Id:   v.idOf(ch.Index),
		Name: ch.Name,
		Unit: ch.Unit,
		Kind: channelKindEvent,
	}
	if ch.NumEvents == 0 {
		return c, nil
	}
	first, last, err := ch.TimeRangeUs(ctx)
	if err != nil {
		return nil, openError(v.asset.ID, err)
	}
	start, end := v.toAbs(first), v.toAbs(last)
	if err := v.checkTimes(ch.Info(), start, end); err != nil {
		return nil, err
	}
	c.StartTime, c.EndTime = uint64(start), uint64(end)
	return c, nil
}

// toAbs converts a bundle time that is already a whole number.
func (v *bundleView) toAbs(t int64) int64 {
	return v.referenceUs + t
}

// checkTimes fails when a time cannot go in the unsigned fields of the API.
func (v *bundleView) checkTimes(info tszarr.ChannelInfo, times ...int64,
) error {
	for _, t := range times {
		if t < 0 {
			return status.Errorf(codes.FailedPrecondition,
				"timeseries-zarr asset %s: channel %s (%q) has an "+
					"absolute time before 1970-01-01, which the "+
					"channel list cannot report",
				v.asset.ID, v.idOf(info.Index), info.Name)
		}
	}
	return nil
}
