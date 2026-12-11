package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	pb "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/config"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/models"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/service"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/shared"
	"github.com/pennsieve/pennsieve-agent/v2/pkg/store"
	"github.com/pennsieve/pennsieve-go-core/pkg/models/manifest/manifestFile"
	"github.com/pennsieve/pennsieve-go/pkg/pennsieve"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
)

type manifestService interface {
	Add(params store.ManifestParams) (*store.Manifest, error)
	GetManifest(manifestId int32) (*store.Manifest, error)
	GetAll() ([]store.Manifest, error)
	RemoveFromManifest(manifestId int32, removePath string) (models.RemoveFromManifestResponse, error)
	RemoveManifest(manifestId int32) error
	GetFiles(manifestId int32, limit int32, offset int32) ([]store.ManifestFile, error)
	ResetStatusForManifest(manifestId int32) error
	GetNumberOfRowsForStatus(manifestId int32, statusArr []manifestFile.Status, invert bool) (int64, error)
	ManifestFilesToChannel(ctx context.Context, manifestId int32, statusArr []manifestFile.Status, walker chan<- store.ManifestFile)
	SyncResponseStatusUpdate(manifestId int32, statusList []manifestFile.FileStatusDTO) error
	SetManifestNodeId(m *store.Manifest, nodeId string) error
	BatchSetFileStatus(uploadIds []string, status manifestFile.Status) error
	AddFiles(records []store.ManifestFileParams) error
}

type DependencyContainer interface {
	SqliteDB() *sql.DB
	TimeseriesStore() store.TimeseriesStore
	TimeseriesService() service.TimeseriesService
	TimeseriesZarrStore() store.TimeseriesZarrStore
	TimeseriesZarrService() service.TimeseriesZarrService
	PennsieveClient() (*pennsieve.Client, error)
	UserSettingsStore() store.UserSettingsStore
	UserInfoStore() store.UserInfoStore
	ManifestStore() store.ManifestStore
	ManifestService() manifestService
	UserService() *service.UserService
	messageSubscribers(message string)
	GetSubscribers() sync.Map
}

type agentServer struct {
	pb.UnimplementedAgentServer

	subscribers sync.Map // subscribers is a concurrent map that holds mapping from a client ID to it's subscriber.
	cancelFncs  sync.Map // cancelFncs is a concurrent map that holds cancel functions for upload routines.
	downloads   sync.Map // downloads holds the cancel function of each running download, by downloadKey.

	grpcServer *grpc.Server
	client     *pennsieve.Client
	sqliteDB   *sql.DB

	timeseriesStore     store.TimeseriesStore
	timeseriesZarrStore store.TimeseriesZarrStore
	userInfoStore       store.UserInfoStore
	userSettingsStore   store.UserSettingsStore
	manifestStore       store.ManifestStore
	manifestFileStore   store.ManifestFileStore

	manifest              manifestService
	user                  *service.UserService
	timeseriesService     service.TimeseriesService
	timeseriesZarrService service.TimeseriesZarrService

	getManifestParamsOverride func() (store.ManifestParams, error)
	uploadManifestOverride    func(context.Context, *pb.UploadManifestRequest) (*pb.SimpleStatusResponse, error)
}

func NewAgentServer(s *grpc.Server) (*agentServer, error) {
	return &agentServer{grpcServer: s}, nil
}

func (s *agentServer) GetSubscribers() sync.Map {
	return s.subscribers
}

func (s *agentServer) ManifestStore() store.ManifestStore {
	if s.manifestStore == nil {
		st := store.NewManifestStore(s.SqliteDB())
		s.manifestStore = st
	}

	return s.manifestStore
}
func (s *agentServer) ManifestFileStore() store.ManifestFileStore {
	if s.manifestFileStore == nil {
		st := store.NewManifestFileStore(s.SqliteDB())
		s.manifestFileStore = st
	}

	return s.manifestFileStore
}
func (s *agentServer) UserSettingsStore() store.UserSettingsStore {
	if s.userSettingsStore == nil {
		st := store.NewUserSettingsStore(s.SqliteDB())
		s.userSettingsStore = st
	}

	return s.userSettingsStore
}
func (s *agentServer) UserInfoStore() store.UserInfoStore {
	if s.userInfoStore == nil {
		st := store.NewUserInfoStore(s.SqliteDB())
		s.userInfoStore = st
	}

	return s.userInfoStore
}
func (s *agentServer) TimeseriesStore() store.TimeseriesStore {
	if s.timeseriesStore == nil {
		s.timeseriesStore = store.NewTimeseriesStore(s.SqliteDB())
	}
	return s.timeseriesStore
}
func (s *agentServer) TimeseriesZarrStore() store.TimeseriesZarrStore {
	if s.timeseriesZarrStore == nil {
		s.timeseriesZarrStore = store.NewTimeseriesZarrStore(s.SqliteDB())
	}
	return s.timeseriesZarrStore
}
func (s *agentServer) PennsieveClient() (*pennsieve.Client, error) {
	if s.client == nil {
		client, err := config.InitPennsieveClient(s.UserSettingsStore(), s.UserInfoStore())
		if err != nil {
			return nil, err
		}
		// Labels the agent's requests (X-Pennsieve-Client), such as its
		// downloads.
		client.GetAPIParams().ClientName = "pennsieve-agent/" + Version
		s.client = client
	}

	return s.client, nil
}
func (s *agentServer) SqliteDB() *sql.DB {
	if s.sqliteDB == nil {
		db, err := config.InitializeDB()
		if err != nil {
			log.Fatal(err)
		}
		s.sqliteDB = db
	}
	return s.sqliteDB
}
func (s *agentServer) UserService() *service.UserService {
	if s.user == nil {
		client, err := s.PennsieveClient()
		if err != nil {
			log.Error(err)
		}

		s.user = service.NewUserService(
			s.UserInfoStore(),
			s.UserSettingsStore(),
			client,
		)
	}

	return s.user
}
func (s *agentServer) ManifestService() manifestService {
	if s.manifest == nil {
		client, err := s.PennsieveClient()
		if err != nil {
			log.Error(err)
		}

		s.manifest = service.NewManifestService(
			s.ManifestStore(),
			s.ManifestFileStore(),
			client,
		)
	}

	return s.manifest
}
func (s *agentServer) TimeseriesService() service.TimeseriesService {
	if s.timeseriesService == nil {
		client, err := s.PennsieveClient()
		if err != nil {
			log.Error(err)
		}

		s.timeseriesService = service.NewTimeseriesService(
			s.TimeseriesStore(),
			client,
			s,
		)
	}

	return s.timeseriesService
}

func (s *agentServer) TimeseriesZarrService() service.TimeseriesZarrService {
	if s.timeseriesZarrService == nil {
		// A package service that is nil makes every package legacy.
		var pkgs pennsieve.PackageService
		client, err := s.PennsieveClient()
		if err != nil {
			log.Error(err)
		} else if client != nil {
			pkgs = client.Package
		}

		s.timeseriesZarrService = service.NewTimeseriesZarrService(
			s.TimeseriesZarrStore(),
			pkgs,
			timeseriesZarrCacheRoot(),
		)
	}

	return s.timeseriesZarrService
}

// timeseriesZarrCacheRoot returns ~/.pennsieve/timeseries-zarr and makes
// sure it exists.
func timeseriesZarrCacheRoot() string {
	homedir, err := os.UserHomeDir()
	if err != nil {
		// Never fall back to a path below the working directory.
		log.Error(err)
		homedir = os.TempDir()
	}
	root := filepath.Join(homedir, ".pennsieve", "timeseries-zarr")
	if err := os.MkdirAll(root, os.ModePerm); err != nil {
		log.Error(err)
	}
	return root
}

// messageSubscribers sends a string message to all grpc-update subscribers and the log
func (s *agentServer) messageSubscribers(message string) {

	// Send message to log
	log.Info("SubscriberMessage: ", message)

	// A list of clients to unsubscribe in case of error
	var unsubscribe []int32

	// Iterate over all subscribers and send data to each client
	s.subscribers.Range(func(k, v interface{}) bool {
		id, ok := k.(int32)
		if !ok {
			log.Error(fmt.Sprintf("Failed to cast subscriber key: %T", k))
			return false
		}
		sub, ok := v.(shared.Sub)
		if !ok {
			log.Error(fmt.Sprintf("Failed to cast subscriber value: %T", v))
			return false
		}
		// Send data over the gRPC Stream to the client
		if err := sub.Stream.Send(&pb.SubscribeResponse{
			Type: pb.SubscribeResponse_EVENT,
			MessageData: &pb.SubscribeResponse_EventInfo{
				EventInfo: &pb.SubscribeResponse_EventResponse{Details: message}},
		}); err != nil {
			log.Warn(fmt.Sprintf("Failed to send data to client: %v", err))
			select {
			case sub.Finished <- true:
				log.Info(fmt.Sprintf("Unsubscribed client: %d", id))
			default:
				// Default case is to avoid blocking in case client has already unsubscribed
			}
			// In case of error the client would re-subscribe so close the subscriber Stream
			unsubscribe = append(unsubscribe, id)
		}
		return true
	})

	// Unsubscribe erroneous client streams
	for _, id := range unsubscribe {
		s.subscribers.Delete(id)
	}
}
