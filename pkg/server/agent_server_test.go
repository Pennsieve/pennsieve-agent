package server

import (
	"context"
	"errors"
	pb "github.com/pennsieve/pennsieve-agent/v2/api/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/suite"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"net"
	"testing"
)

type GRPCTestSuite struct {
	ServerTestSuite
	ctx        context.Context
	listener   *bufconn.Listener
	grpcServer *grpc.Server
	grpcClient pb.AgentClient
}

func (s *GRPCTestSuite) SetupTest() {
	s.ServerTestSuite.SetupTest()
	buffer := 1024 * 1024
	s.listener = bufconn.Listen(buffer)

	s.grpcServer = grpc.NewServer()
	pb.RegisterAgentServer(s.grpcServer, s.testServer)
	srv, lis := s.grpcServer, s.listener
	go func() {
		// A test can end before Serve starts, and then Serve returns
		// ErrServerStopped. Failing the test from here would run after
		// it ended, so only a real error is logged; the calls of the
		// test fail on their own when the server is not serving.
		err := srv.Serve(lis)
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			logrus.Error("error starting GRPC server: ", err)
		}
	}()

	s.ctx = context.Background()
	conn, err := grpc.DialContext(s.ctx, "",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return s.listener.Dial()
		}), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		s.FailNow("error connecting to GRPC server: ", err)
	}

	s.grpcClient = pb.NewAgentClient(conn)
}

func (s *GRPCTestSuite) TearDownTest() {
	// Stop first: Serve then returns nil instead of a listener error.
	s.grpcServer.Stop()
	err := s.listener.Close()
	s.ServerTestSuite.TearDownTest()
	s.NoError(err)
}

func (s *GRPCTestSuite) TestPing() {
	req := pb.PingRequest{}
	resp, err := s.grpcClient.Ping(s.ctx, &req)
	if s.NoError(err) {
		s.True(resp.Success)
	}
}

func (s *GRPCTestSuite) TestVersion() {
	expectedVersion := "grpc-test"
	Version = expectedVersion
	req := pb.VersionRequest{}
	resp, err := s.grpcClient.Version(s.ctx, &req)
	if s.NoError(err) {
		s.Equal(expectedVersion, resp.Version)
		s.Equal(logrus.GetLevel().String(), resp.LogLevel)
	}
}

func TestGRPCSuite(t *testing.T) {
	suite.Run(t, new(GRPCTestSuite))
}
