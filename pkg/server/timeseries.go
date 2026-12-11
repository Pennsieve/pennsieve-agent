package server

import (
	"context"
	"errors"
	"fmt"
	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/models"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/service"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"slices"
	"sync"
)

const (
	// timeseriesSourceLegacy and timeseriesSourceZarr are the values of
	// GetTimeseriesChannelsResponse.source.
	timeseriesSourceLegacy = "timeseries"
	timeseriesSourceZarr   = "timeseries-zarr"
)

// resolveZarrAsset returns the timeseries-zarr asset of the package, or nil
// when the package is served from the legacy time series API. An error is a
// gRPC status.
func (s *agentServer) resolveZarrAsset(ctx context.Context,
	datasetID, packageID string, refresh bool) (*service.ZarrAsset, error) {
	asset, err := s.TimeseriesZarrService().Resolve(ctx, datasetID,
		packageID, refresh)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	return asset, nil
}

func (s *agentServer) GetTimeseriesChannels(ctx context.Context, req *api.GetTimeseriesChannelsRequest) (*api.GetTimeseriesChannelsResponse, error) {

	log.Info(fmt.Sprintf("GetTimeseriesChannels called %s - %s", req.DatasetId, req.PackageId))

	asset, err := s.resolveZarrAsset(ctx, req.DatasetId, req.PackageId,
		req.Refresh)
	if err != nil {
		return nil, err
	}
	if asset != nil {
		// A zarr asset never falls back to the legacy API.
		channels, err := s.TimeseriesZarrService().Channels(ctx, asset,
			req.IncludeEvents)
		if err != nil {
			return nil, err
		}
		return &api.GetTimeseriesChannelsResponse{
			Channel: channels,
			Source:  timeseriesSourceZarr,
		}, nil
	}

	channels, err := s.TimeseriesService().GetChannelsForPackage(ctx, req.DatasetId, req.PackageId, req.Refresh)
	if err != nil {
		return nil, err
	}

	var response []*api.TimeseriesChannel
	for _, channel := range channels {
		ch := api.TimeseriesChannel{
			Id:        channel.ChannelNodeId,
			Name:      channel.Name,
			StartTime: uint64(channel.Start),
			EndTime:   uint64(channel.End),
			Unit:      channel.Unit,
			Rate:      float32(channel.Rate),
			Kind:      "continuous",
			RateHz:    channel.Rate,
		}

		response = append(response, &ch)
	}

	return &api.GetTimeseriesChannelsResponse{
		Channel: response,
		Source:  timeseriesSourceLegacy,
	}, nil
}

func (s *agentServer) GetTimeseriesRangeForChannels(req *api.GetTimeseriesRangeRequest, stream api.Agent_GetTimeseriesRangeForChannelsServer) error {

	log.Info("GetTimeseriesRangeForChannels called - ", req.DatasetId, req.PackageId, req.RelativeTime)

	asset, err := s.resolveZarrAsset(stream.Context(), req.DatasetId,
		req.PackageId, req.Refresh)
	if err != nil {
		return err
	}
	if asset != nil {
		// A zarr asset never falls back to the legacy API.
		return s.TimeseriesZarrService().StreamRange(stream.Context(),
			asset, req, stream.Send)
	}

	rangeChannel := make(chan models.TsBlock, 15)
	ctx := context.Background()

	tsService := s.TimeseriesService()

	// If channelIds not provided, then get all channels
	channels := req.ChannelIds
	minStartTime := 0

	response, err := tsService.GetChannelsForPackage(ctx, req.GetDatasetId(), req.GetPackageId(), req.Refresh)

	if len(channels) == 0 {
		log.Info("No Channels Supplied --> Returning all channels")
		for _, ch := range response {

			// Sending channel info to client.
			err = tsService.StreamChannelInfoToClient(ctx, ch, stream)
			if err != nil {
				log.Error("Error streaming channel info to client: ", err)
			}

			if minStartTime == 0 || minStartTime > int(ch.Start) {
				minStartTime = int(ch.Start)
			}

			channels = append(channels, ch.ChannelNodeId)
		}
	} else {
		for _, ch := range response {
			if slices.Contains(channels, ch.ChannelNodeId) {
				minStartTime = int(ch.Start)

				// Sending channel info to client.
				err = tsService.StreamChannelInfoToClient(ctx, ch, stream)
				if err != nil {
					log.Error("Error streaming channel info to client: ", err)
				}

			}
		}
	}

	log.Debug("req time: ", req.StartTime, req.EndTime)

	useStartTime, useEndTime := legacyRangeWindow(req, minStartTime)

	log.Debug("use time: ", useStartTime, useEndTime)

	// Create WaitGroup: The waitgroup is canceled when all blocks are streamed to client
	var streamWg sync.WaitGroup
	streamWg.Add(1)

	// Use the service to get the blocks for range and put them on channel once available locally
	go func() {
		defer close(rangeChannel)

		// TODO: Update service to take a list of channels
		err := tsService.GetRangeBlocksForChannels(
			ctx, req.DatasetId, req.PackageId, channels, useStartTime, useEndTime, rangeChannel)
		if err != nil {
			log.Error("GetTimeseriesRangeForChannels err: ", err)
		}

	}()

	// Use the service to grab local blocks of data and Stream to client over gRPC
	go func() {
		tsService.StreamBlocksToClient(ctx, rangeChannel, useStartTime, useEndTime, stream)
		defer streamWg.Done()
	}()

	// Wait for WaitGroup to be Done to keep gRPC Stream open until all data is sent to client.
	streamWg.Wait()
	log.Debug("returning from function")

	return nil
}

// legacyRangeWindow returns the window of the request for the legacy time
// series API. start_us and end_us win over the float fields. With
// relative_time, the float fields are seconds and the integer fields
// microseconds, and both count from minStartTime.
func legacyRangeWindow(req *api.GetTimeseriesRangeRequest,
	minStartTime int) (start, end uint64) {
	pick := func(us *int64, f float32) uint64 {
		switch {
		case us != nil && req.RelativeTime:
			return uint64(*us) + uint64(minStartTime)
		case us != nil:
			return uint64(*us)
		case req.RelativeTime:
			return uint64(f*1000000) + uint64(minStartTime)
		default:
			return uint64(f)
		}
	}
	return pick(req.StartUs, req.StartTime), pick(req.EndUs, req.EndTime)
}

// GetTimeseriesEvents streams the events of the event channels of a package.
// Only a timeseries-zarr asset holds event channels, so a package without
// one fails.
func (s *agentServer) GetTimeseriesEvents(
	req *api.GetTimeseriesEventsRequest,
	stream api.Agent_GetTimeseriesEventsServer) error {

	log.Info("GetTimeseriesEvents called - ", req.DatasetId, req.PackageId)

	asset, err := s.resolveZarrAsset(stream.Context(), req.DatasetId,
		req.PackageId, false)
	if err != nil {
		return err
	}
	if asset == nil {
		return status.Errorf(codes.FailedPrecondition,
			"package %s has no ready timeseries-zarr viewer asset; "+
				"event channels need one", req.PackageId)
	}
	return s.TimeseriesZarrService().StreamEvents(stream.Context(), asset,
		req, stream.Send)
}

func (s *agentServer) ResetCache(ctx context.Context, req *api.ResetCacheRequest) (*api.SimpleStatusResponse, error) {

	resetAll := true
	packageId := ""
	if req.Id != nil {
		resetAll = false
		packageId = req.GetId()
	}

	log.Info(fmt.Sprintf("%v - %s", resetAll, packageId))

	// Reset both caches and report every failure.
	tsService := s.TimeseriesService()
	err := errors.Join(
		tsService.ResetCache(ctx, packageId, resetAll),
		s.TimeseriesZarrService().ResetCache(ctx, packageId, resetAll),
	)
	if err != nil {
		log.Error("ResetCache err: ", err)
		return nil, err
	}

	response := api.SimpleStatusResponse{Status: "Success"}
	return &response, nil
}
