package service

import (
	"math"
	"strconv"

	tszarr "github.com/pennsieve/timeseries-zarr-go"
)

// bundleView is an open bundle of one asset, with the values that map the
// bundle to the Pennsieve API: the reference time that turns bundle times
// into absolute times, and the channel ids that the API exposes. They are
// computed once, when the bundle is opened, so the library stays free of
// Pennsieve rules.
type bundleView struct {
	asset  *ZarrAsset
	bundle *tszarr.Bundle

	// referenceUs is the reference time of the bundle in microseconds
	// since the Unix epoch, or 0 when the bundle states none.
	referenceUs int64
	// ids holds the exposed id of every channel, at the index of the
	// channel. An entry is "" when the bundle has no channel with that
	// index.
	ids []string
	// byID maps an exposed id to its channel.
	byID map[string]tszarr.Channel
}

// newBundleView computes the reference time and the exposed ids of the
// bundle.
//
// If every channel has a non-empty producer id and all of them are unique,
// the API exposes the ids. Otherwise, it exposes the decimal channel index
// of every channel, so that an id never changes meaning between channels.
func newBundleView(asset *ZarrAsset, bundle *tszarr.Bundle) *bundleView {
	v := &bundleView{
		asset:  asset,
		bundle: bundle,
		byID:   map[string]tszarr.Channel{},
	}
	if rec, ok := bundle.Recording(); ok && !rec.ReferenceTime.IsZero() {
		v.referenceUs = rec.ReferenceTime.UnixMicro()
	}

	channels := bundle.Channels()
	useIDs := true
	seen := make(map[string]bool, len(channels))
	maxIndex := -1
	for _, ch := range channels {
		info := ch.Info()
		if info.ID == "" || seen[info.ID] {
			useIDs = false
		}
		seen[info.ID] = true
		maxIndex = max(maxIndex, info.Index)
	}

	v.ids = make([]string, maxIndex+1)
	for _, ch := range channels {
		info := ch.Info()
		id := strconv.Itoa(info.Index)
		if useIDs {
			id = info.ID
		}
		v.ids[info.Index] = id
		v.byID[id] = ch
	}
	return v
}

// idOf returns the exposed id of the channel with the index. An index that
// has no channel, such as an event channel bit that points nowhere, gets
// its decimal index.
func (v *bundleView) idOf(index int) string {
	if index >= 0 && index < len(v.ids) && v.ids[index] != "" {
		return v.ids[index]
	}
	return strconv.Itoa(index)
}

// abs converts a bundle time in microseconds to an absolute time, rounding
// it to a whole microsecond first.
func (v *bundleView) abs(t float64) int64 {
	return v.referenceUs + int64(math.Round(t))
}

// toBundle converts an absolute time in microseconds to a bundle time.
func (v *bundleView) toBundle(absUs int64) int64 {
	return absUs - v.referenceUs
}
