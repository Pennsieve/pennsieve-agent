package shared

import (
	"context"
	"errors"
	"fmt"
	api "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve/models/download"
	log "github.com/sirupsen/logrus"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type Downloader interface {
	DownloadFileFromPresignedUrl(
		ctx context.Context,
		url string,
		targetLocation string,
		downloadId string) (uint32, error)
	DownloadManifest(ctx context.Context, d ManifestDownload, first *download.ManifestPage) (ManifestResult, error)
}

// StatusError is a download the storage server refused, such as an expired
// link (403).
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("download refused: HTTP %d", e.StatusCode)
}

var (
	// How long to wait for response headers, and for the next bytes of a body.
	responseTimeout = 60 * time.Second
	stallTimeout    = 60 * time.Second
)

// downloadClient has no overall timeout because files can be large.
var downloadClient = newDownloadClient()

func newDownloadClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Above the 5 workers, so connections are reused.
	transport.MaxIdleConnsPerHost = 16
	transport.ResponseHeaderTimeout = responseTimeout
	return &http.Client{Transport: transport}
}

var errStalled = errors.New("no data received for too long")

// stallReader runs timer only while blocked in a body read, so a body that
// stops sending bytes gets cancelled when the timer fires.
type stallReader struct {
	r     io.Reader
	timer *time.Timer
}

func (sr *stallReader) Read(p []byte) (int, error) {
	sr.timer.Reset(stallTimeout)
	n, err := sr.r.Read(p)
	sr.timer.Stop()
	return n, err
}

type Subscriber interface {
	GetSubscribers() sync.Map
}

type downloader struct {
	server          Subscriber
	pennsieveClient *pennsieve.Client
}

func NewDownloader(s Subscriber, client *pennsieve.Client) downloader {
	return downloader{server: s, pennsieveClient: client}
}

type ProgressReader struct {
	Reader io.Reader
	Size   int64
	Pos    int64
	s      *downloader
	Name   string
	crc32  uint32
}

func (pr *ProgressReader) Read(p []byte) (int, error) {
	crc := crc32.Update(pr.crc32, crc32.IEEETable, p)
	n, err := pr.Reader.Read(p)
	if err == nil {
		pr.Pos += int64(n)
		pr.crc32 = crc
		pr.s.updateDownloadSubscribers(pr.Size, pr.Pos, pr.Name, api.SubscribeResponse_DownloadStatusResponse_IN_PROGRESS)
	}
	return n, err
}

// downloadFileFromPresignedUrl downloads a file from a presigned URL
//
//	downloadId is a unique id that is associated with the download (i.e. packageId, or manifestId)
//	targetLocation is the absolute path and file-name where the downloaded content is stored
func (s *downloader) DownloadFileFromPresignedUrl(ctx context.Context, url string, targetLocation string, downloadId string) (uint32, error) {

	// Cancelled with ctx, or by the stall timer below.
	ctx, cancelFnc := context.WithCancelCause(ctx)
	defer cancelFnc(nil)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return 0, err
	}

	// Not the URL: it carries a signature.
	log.Infof("Downloading %s", targetLocation)

	resp, err := downloadClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func(Body io.ReadCloser) {
		err := Body.Close()
		if err != nil {
			log.Warnf("Failed to close response body: %v", err)
		}
	}(resp.Body)

	stall := time.AfterFunc(stallTimeout, func() { cancelFnc(errStalled) })
	defer stall.Stop()

	if resp.StatusCode != http.StatusOK {
		log.Infof("Error while downloading: %v", resp.StatusCode)
		// Read the error body so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return 0, &StatusError{StatusCode: resp.StatusCode}
	}

	f, err := os.OpenFile(targetLocation, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return 0, err
	}
	defer func(f *os.File) {
		err := f.Close()
		if err != nil {
			log.Warnf("Failed to close response body: %v", err)
		}
	}(f)

	progressReader := &ProgressReader{
		Reader: &stallReader{r: resp.Body, timer: stall},
		Size:   resp.ContentLength,
		s:      s,
		Name:   targetLocation,
		crc32:  0,
	}

	if _, err = io.Copy(f, progressReader); err != nil {
		if context.Cause(ctx) == errStalled {
			err = errStalled
		}
		log.Infof("Error while downloading: %v", err)

		// Repopulate dummy file with the packageID
		f, openErr := os.OpenFile(targetLocation, os.O_TRUNC|os.O_WRONLY, 0644)
		if openErr != nil {
			log.Warnf("Failed to write PackageID: %v", openErr)
			return 0, err
		}
		defer func(f *os.File) {
			_ = f.Close()
		}(f)

		if _, writeErr := f.WriteString(downloadId); writeErr != nil {
			log.Warnf("Failed to write PackageID to file: %v", writeErr)
			return 0, err
		}
		return 0, err
	}

	s.updateDownloadSubscribers(resp.ContentLength, resp.ContentLength, targetLocation, api.SubscribeResponse_DownloadStatusResponse_COMPLETE)

	return progressReader.crc32, nil

}

// updateDownloadSubscribers sends download-progress updates to all grpc-update subscribers.
func (s *downloader) updateDownloadSubscribers(total int64, current int64, name string,
	status api.SubscribeResponse_DownloadStatusResponse_DownloadStatus) {
	// A list of clients to unsubscribe in case of error
	var unsubscribe []int32

	// Iterate over all subscribers and send data to each client
	subscribers := s.server.GetSubscribers()
	subscribers.Range(func(k, v interface{}) bool {
		id, ok := k.(int32)
		if !ok {
			log.Error(fmt.Sprintf("Failed to cast subscriber key: %T", k))
			return false
		}
		sub, ok := v.(Sub)
		if !ok {
			log.Error(fmt.Sprintf("Failed to cast subscriber value: %T", v))
			return false
		}
		// Send data over the gRPC stream to the client
		if err := sub.Stream.Send(&api.SubscribeResponse{
			Type: 4,
			MessageData: &api.SubscribeResponse_DownloadStatus{
				DownloadStatus: &api.SubscribeResponse_DownloadStatusResponse{
					FileId:  strings.TrimSuffix(name, PartSuffix),
					Total:   total,
					Current: current,
					Status:  status,
				}},
		}); err != nil {

			select {
			case sub.Finished <- true:
				log.Info(fmt.Sprintf("Unsubscribed client: %d", id))
			default:
				log.Warn(fmt.Sprintf("Failed to send data to client: %v", err))
				// Default case is to avoid blocking in case client has already unsubscribed
			}
			// In case of error the client would re-subscribe so close the subscriber stream
			unsubscribe = append(unsubscribe, id)
		}
		return true
	})

	// Unsubscribe erroneous client streams
	for _, id := range unsubscribe {
		subscribers := s.server.GetSubscribers()
		subscribers.Delete(id)
	}
}
