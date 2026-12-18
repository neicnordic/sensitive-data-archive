package reencrypt

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Config contains the connection settings for the re-encryption service.
type Config struct {
	Host        string
	Port        int
	Timeout     int // Request timeout in seconds.
	ClientCreds credentials.TransportCredentials
}

// CallReencryptHeader re-encrypts the header of a file using the public key
// provided and returns the new header. It uses the supplied gRPC transport
// credentials, or an insecure connection if no credentials are supplied.
func CallReencryptHeader(oldHeader []byte, c4ghPubKey string, grpcConf Config) ([]byte, error) {
	var opts []grpc.DialOption
	switch {
	case grpcConf.ClientCreds != nil:
		opts = append(opts, grpc.WithTransportCredentials(grpcConf.ClientCreds))
	default:
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	conn, err := grpc.NewClient(fmt.Sprintf("%s:%d", grpcConf.Host, grpcConf.Port), opts...)
	if err != nil {
		log.Errorf("failed to open a new gRPC channel, reason: %v", err)

		return nil, err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(grpcConf.Timeout)*time.Second)
	defer cancel()

	c := NewReencryptClient(conn)
	res, err := c.ReencryptHeader(ctx, &ReencryptRequest{Oldheader: oldHeader, Publickey: c4ghPubKey})
	if err != nil {
		log.Errorf("failed to connect to the reencrypt service, reason %v", err)

		return nil, err
	}

	return res.Header, nil
}
