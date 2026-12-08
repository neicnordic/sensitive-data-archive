// The api service exposes a set of http(s) endpoints to interface towards the sensitive-data-archive
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/casbin/casbin/v2"
	"github.com/casbin/casbin/v2/model"
	"github.com/lestrrat-go/jwx/v4/jwk"
	apiconfig "github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/api/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/audit"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/brokerconfig/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database/postgres"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/inboxpath"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/jsonadapter"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/userauth"
	broker "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2/rabbitmq"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/config/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/locationbroker"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
)

type dataset struct {
	AccessionIDs      []string          `json:"accession_ids"`
	DatasetID         string            `json:"dataset_id"`
	FileDownloadPaths map[string]string `json:"file_download_paths,omitempty"`
}

type API struct {
	grpcClient  *grpc.ClientConn
	auth        *userauth.ValidateFromToken
	enforcer    *casbin.Enforcer
	server      *http.Server
	inboxReader storage.Reader
	inboxWriter storage.Writer
	db          database.Database
	mq          broker.Broker
	auditLogger audit.Logger
}

func main() {
	if err := run(); err != nil {
		slog.Error("api service failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := config.Load(); err != nil {
		return fmt.Errorf("failed to load config: %v", err)
	}

	shutdown, err := observability.SetupOTelSDK(ctx, "sda-api")
	if err != nil {
		return fmt.Errorf("failed to setup OTel SDK: %v", err)
	}
	defer func() {
		otelShutdownCtx, otelShutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := shutdown(otelShutdownCtx); err != nil {
			slog.Error("failed to shutdown OTel SDK", "err", err)
		}
		otelShutdownCancel()
	}()

	ctx, startupSpan := observability.StartSpan(ctx, "start up")
	defer startupSpan.End()

	if err := inboxpath.Load(); err != nil {
		return fmt.Errorf("failed to load inbox path config: %v", err)
	}

	db, err := postgres.NewPostgresSQLDatabase(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize sda db, due to: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			slog.Error("failed to close database", slog.Any("error", err))
		}
	}()
	if dbSchemaVersion, err := db.SchemaVersion(); err != nil || dbSchemaVersion < 28 {
		return errors.Join(errors.New("database schema v28 is required"), err)
	}

	mq, err := rabbitmq.NewRabbitMQBroker(ctx, brokerconfig.Config())
	if err != nil {
		return fmt.Errorf("failed to initialize mq broker, due to: %v", err)
	}
	defer mq.Close()

	lb, err := locationbroker.NewLocationBroker(db)
	if err != nil {
		return fmt.Errorf("failed to initialize new location broker, due to: %v", err)
	}
	inboxWriter, err := storage.NewWriter(ctx, "inbox", lb)
	if err != nil {
		return fmt.Errorf("failed to initialize inbox writer, due to: %v", err)
	}
	inboxReader, err := storage.NewReader(ctx, "inbox")
	if err != nil {
		return fmt.Errorf("failed to initialize inbox reader, reason: %v", err)
	}

	jwtPubKeyURL := apiconfig.JwtPubKeyURL()
	jwtPubKeyPath := apiconfig.JwtPubKeyPath()
	auth := userauth.NewValidateFromToken(jwk.NewSet())

	if jwtPubKeyURL != "" {
		if err := auth.FetchJwtPubKeyURL(ctx, jwtPubKeyURL); err != nil {
			return fmt.Errorf("failed to read JWT public key URL, reason: %v", err)
		}
	}

	if jwtPubKeyPath != "" {
		if err := auth.ReadJwtPubKeyPath(jwtPubKeyPath); err != nil {
			return fmt.Errorf("failed to read JWT public key path, reason: %v", err)
		}
	}

	m, err := model.NewModelFromString(jsonadapter.Model)
	if err != nil {
		return errors.New("failed to create json adapter model")
	}

	rbacFile, err := os.ReadFile(apiconfig.RbacFile())
	if err != nil {
		return fmt.Errorf("faield to read RBAC file, reason: %v", err)
	}

	e, err := casbin.NewEnforcer(m, jsonadapter.NewAdapter(&rbacFile))
	if err != nil {
		return fmt.Errorf("failed to create new casbin enforcer instance, reason: %v", err)
	}

	creds, err := apiconfig.GrpcCreds()
	if err != nil {
		return err
	}

	var opts []grpc.DialOption
	opts = append(opts, grpc.WithTransportCredentials(creds))

	conn, err := grpc.NewClient(apiconfig.GrpcAddr(), append(opts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))...)
	if err != nil {
		slog.Error("failed to connect to reencrypt service", "err", err)

		return err
	}
	defer conn.Close()

	app := API{grpcClient: conn, auth: auth, enforcer: e, inboxReader: inboxReader, inboxWriter: inboxWriter, db: db, mq: mq, auditLogger: audit.NewStdoutLogger()}

	serverErr := make(chan error, 1)
	addr := apiconfig.APIAddr()
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	app.server = &http.Server{
		Addr:              addr,
		Handler:           app.routes(),
		TLSConfig:         cfg,
		TLSNextProto:      make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		ReadHeaderTimeout: 20 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      2 * time.Minute,
	}

	go func() {
		slog.Info("starting", "addr", addr)
		if apiconfig.ExternalTLS() {
			if err := app.server.ListenAndServeTLS(apiconfig.ClientCert(), apiconfig.ClientKey()); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- fmt.Errorf("failed to start https server, due to: %v", err)
			}
		} else {
			if err := app.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- fmt.Errorf("failed to start http server, due to: %v", err)
			}
		}
	}()
	defer func() {
		serverShutdownCtx, serverShutdownCancel := context.WithTimeout(ctx, 10*time.Second)
		if err := app.server.Shutdown(serverShutdownCtx); err != nil {
			slog.Error("failed to shutdown", "err", err)
		}
		serverShutdownCancel()
	}()

	startupSpan.End()
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	select {
	case <-sigc:
		return nil
	case err := <-serverErr:
		return err
	}
}
