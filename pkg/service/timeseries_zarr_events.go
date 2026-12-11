package service

import (
	"context"
	"fmt"
	"math"

	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	tszarr "github.com/pennsieve/timeseries-zarr-go"
)

const (
	// zarrEventsMaxEvents is the most events in one library batch.
	zarrEventsMaxEvents = 16384

	// zarrEventsMaxBytes is the estimated size at which an event message
	// is split. It is well under the 4 MiB limit of a gRPC message.
	zarrEventsMaxBytes = 1 << 20
)

func (s *timeseriesZarrService) StreamEvents(ctx context.Context,
	asset *ZarrAsset, req *api.GetTimeseriesEventsRequest,
	send func(*api.GetTimeseriesEventsResponse) error) error {
	v, err := s.Open(ctx, asset)
	if err != nil {
		return err
	}
	return v.streamEvents(ctx, req, send)
}

// streamEvents sends the EventChannelInfo of every requested event channel,
// and then the events of the window of each of them, one channel after the
// other.
func (v *bundleView) streamEvents(ctx context.Context,
	req *api.GetTimeseriesEventsRequest,
	send func(*api.GetTimeseriesEventsResponse) error) error {
	chans, err := v.eventChannels(req.ChannelIds, send)
	if err != nil {
		return err
	}
	for _, ch := range chans {
		err := send(&api.GetTimeseriesEventsResponse{
			MessageData: &api.GetTimeseriesEventsResponse_Channel{
				Channel: v.eventInfo(ch),
			},
		})
		if err != nil {
			return err
		}
	}

	// An unset bound leaves that side of the window open.
	start, end := int64(math.MinInt64), int64(math.MaxInt64)
	if req.StartUs != nil {
		start = v.toBundle(*req.StartUs)
	}
	if req.EndUs != nil {
		end = v.toBundle(*req.EndUs)
	}
	if end <= start {
		return nil
	}
	for _, ch := range chans {
		err := v.streamEventChannel(ctx, ch, start, end,
			req.IncludeWaveforms, send)
		if err != nil {
			return err
		}
	}
	return nil
}

// eventChannels resolves the requested ids to event channels. An empty list
// selects every event channel. An id that is unknown, or that names a
// continuous channel, sends an error message and is left out. A repeated id
// counts once.
func (v *bundleView) eventChannels(ids []string,
	send func(*api.GetTimeseriesEventsResponse) error,
) ([]*tszarr.EventChannel, error) {
	if len(ids) == 0 {
		return v.bundle.Events(), nil
	}
	var out []*tszarr.EventChannel
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var msg string
		switch ch := v.byID[id].(type) {
		case *tszarr.EventChannel:
			out = append(out, ch)
			continue
		case *tszarr.ContinuousChannel:
			msg = fmt.Sprintf("channel %s is a continuous channel: "+
				"use GetTimeseriesRangeForChannels", id)
		default:
			msg = fmt.Sprintf("channel %s not found", id)
		}
		err := send(&api.GetTimeseriesEventsResponse{
			MessageData: &api.GetTimeseriesEventsResponse_Error{
				Error: &api.GetTimeseriesRangeResponse_ErrorData{Info: msg},
			},
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// eventInfo describes an event channel for the client.
func (v *bundleView) eventInfo(ch *tszarr.EventChannel,
) *api.EventChannelInfo {
	info := &api.EventChannelInfo{
		Id:           v.idOf(ch.Index),
		Name:         ch.Name,
		Unit:         ch.Unit,
		LabelNames:   ch.LabelNames,
		HasDurations: ch.HasDurations,
		HasLabels:    ch.HasLabels,
		HasValues:    ch.HasValues,
		HasText:      ch.HasText,
		HasChannels:  ch.HasChannels,
		HasWaveforms: ch.HasWaveforms,
		NumEvents:    ch.NumEvents,
	}
	if w := ch.Waveform; w != nil {
		info.WaveformPeriodUs = w.PeriodUs
		info.WaveformEventSample = int32(w.EventSample)
		info.WaveformPoints = int32(w.Samples)
	}
	return info
}

// streamEventChannel sends the events of one channel in the bundle window
// [start, end) as EventBatch messages.
func (v *bundleView) streamEventChannel(ctx context.Context,
	ch *tszarr.EventChannel, start, end int64, waveforms bool,
	send func(*api.GetTimeseriesEventsResponse) error) error {
	opts := &tszarr.EventReadOptions{
		MaxEvents: zarrEventsMaxEvents,
		Waveforms: waveforms,
	}
	id := v.idOf(ch.Index)
	for batch, err := range ch.Read(ctx, start, end, opts) {
		if err != nil {
			return openError(v.asset.ID, err)
		}
		whole := v.eventBatch(id, batch)
		for _, part := range splitEventBatch(whole, zarrEventsMaxBytes) {
			err := send(&api.GetTimeseriesEventsResponse{
				MessageData: &api.GetTimeseriesEventsResponse_Events{
					Events: part,
				},
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// eventBatch converts a batch of the library: the times become absolute,
// the channel indices exposed ids, and the labels 32 bit. A column that the
// channel lacks stays empty.
func (v *bundleView) eventBatch(id string, b tszarr.EventBatch,
) *api.EventBatch {
	out := &api.EventBatch{
		ChannelId:   id,
		TimesUs:     make([]int64, len(b.TimesUs)),
		DurationsUs: b.DurationsUs,
		Values:      b.Values,
		Text:        b.Text,
		Waveforms:   b.Waveforms,
	}
	for i, t := range b.TimesUs {
		out.TimesUs[i] = v.referenceUs + t
	}
	if b.Labels != nil {
		out.Labels = make([]uint32, len(b.Labels))
		for i, l := range b.Labels {
			out.Labels[i] = uint32(l)
		}
	}
	if b.Channels != nil {
		out.Channels = make([]*api.EventChannelSet, len(b.Channels))
		for i, set := range b.Channels {
			ids := make([]string, len(set))
			for j, index := range set {
				ids[j] = v.idOf(index)
			}
			out.Channels[i] = &api.EventChannelSet{ChannelIds: ids}
		}
	}
	return out
}

// splitEventBatch cuts a batch into consecutive batches whose estimated
// size is at most maxBytes, except that every batch holds at least one
// event. No event is lost or repeated, and the order stays.
//
// The estimate counts 8 bytes for a time, 8 for a duration, 4 for a label,
// 4 for a value, the length of the text plus 2, the length of each channel
// id plus 2, and 4 for each waveform sample. A column that is empty counts
// nothing. A batch that fits is returned as it is.
func splitEventBatch(b *api.EventBatch, maxBytes int) []*api.EventBatch {
	n := len(b.TimesUs)
	points := 0
	if n > 0 {
		points = len(b.Waveforms) / n
	}

	var out []*api.EventBatch
	from, size := 0, 0
	for i := 0; i < n; i++ {
		cost := eventSize(b, i, points)
		if i > from && size+cost > maxBytes {
			out = append(out, sliceEventBatch(b, from, i, points))
			from, size = i, 0
		}
		size += cost
	}
	if from == 0 {
		return []*api.EventBatch{b}
	}
	return append(out, sliceEventBatch(b, from, n, points))
}

// eventSize estimates the size of event i of the batch.
func eventSize(b *api.EventBatch, i, points int) int {
	size := 8
	if len(b.DurationsUs) > 0 {
		size += 8
	}
	if len(b.Labels) > 0 {
		size += 4
	}
	if len(b.Values) > 0 {
		size += 4
	}
	if len(b.Text) > 0 {
		size += len(b.Text[i]) + 2
	}
	if len(b.Channels) > 0 {
		for _, id := range b.Channels[i].ChannelIds {
			size += len(id) + 2
		}
	}
	return size + 4*points
}

// sliceEventBatch returns the events [from, to) of the batch.
func sliceEventBatch(b *api.EventBatch, from, to, points int,
) *api.EventBatch {
	out := &api.EventBatch{
		ChannelId: b.ChannelId,
		TimesUs:   b.TimesUs[from:to],
	}
	if len(b.DurationsUs) > 0 {
		out.DurationsUs = b.DurationsUs[from:to]
	}
	if len(b.Labels) > 0 {
		out.Labels = b.Labels[from:to]
	}
	if len(b.Values) > 0 {
		out.Values = b.Values[from:to]
	}
	if len(b.Text) > 0 {
		out.Text = b.Text[from:to]
	}
	if len(b.Channels) > 0 {
		out.Channels = b.Channels[from:to]
	}
	if len(b.Waveforms) > 0 {
		out.Waveforms = b.Waveforms[from*points : to*points]
	}
	return out
}
