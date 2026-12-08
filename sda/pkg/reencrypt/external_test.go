package reencrypt_test

import (
	"context"
	"net"
	"testing"

	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/reencrypt"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type server struct {
	reencrypt.UnimplementedReencryptServer
	requests chan *reencrypt.ReencryptRequest
}

func (s *server) ReencryptHeader(_ context.Context, req *reencrypt.ReencryptRequest) (*reencrypt.ReencryptResponse, error) {
	s.requests <- req

	return &reencrypt.ReencryptResponse{Header: []byte("new header")}, nil
}

func TestExternalClient(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	handler := &server{requests: make(chan *reencrypt.ReencryptRequest, 1)}
	reencrypt.RegisterReencryptServer(srv, handler)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	cfg := reencrypt.Config{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Timeout: 2}
	result, err := reencrypt.CallReencryptHeader([]byte("old header"), "public key", cfg)
	require.NoError(t, err)
	require.Equal(t, []byte("new header"), result)
	request := <-handler.requests
	require.Equal(t, []byte("old header"), request.Oldheader)
	require.Equal(t, "public key", request.Publickey)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	var response reencrypt.ReencryptResponse
	err = conn.Invoke(context.Background(), "/reencrypt.Reencrypt/ReencryptHeader",
		&reencrypt.ReencryptRequest{Oldheader: []byte("legacy header"), Publickey: "legacy key"}, &response)
	require.NoError(t, err)
	require.Equal(t, []byte("new header"), response.Header)
	request = <-handler.requests
	require.Equal(t, []byte("legacy header"), request.Oldheader)
	require.Equal(t, "legacy key", request.Publickey)
}
