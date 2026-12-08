// The backup command accepts messages with accessionIDs for
// ingested files and copies them to the second storage.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/neicnordic/crypt4gh/model/headers"
	syncconf "github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/sync/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/brokerconfig/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database/postgres"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/schema"
	broker "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2/rabbitmq"
	configv2 "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/config/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/locationbroker"
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/crypto/chacha20poly1305"
)

type sync struct {
	archiveC4ghPrivateKey, syncC4ghPubKey *[32]byte
	db                                    database.Database
	broker                                broker.Broker
	archiveReader                         storage.Reader
	syncWriter                            storage.Writer
	schemaPath                            string
	syncDatasetWithPrefix                 string
	remoteURL, remoteUser, remotePassword string
}

// reEncryptHeader wraps headers.ReEncryptHeader and turns a panic from the
// crypt4gh header parser into an error. A packet that decrypts with the archive
// key but has an unknown packet type makes the parser panic on crypt4gh
// v1.15.0; recovering keeps a single bad header from crashing sync.
func reEncryptHeader(oldHeader []byte, privateKey [chacha20poly1305.KeySize]byte, publicKeyList [][chacha20poly1305.KeySize]byte) (newHeader []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			newHeader = nil
			err = fmt.Errorf("panic while reencrypting crypt4gh header: %v", r)
		}
	}()

	return headers.ReEncryptHeader(oldHeader, privateKey, publicKeyList)
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := configv2.Load(); err != nil {
		return fmt.Errorf("failed to load config: %v", err)
	}

	shutdown, err := observability.SetupOTelSDK(ctx, "sda-sync")
	if err != nil {
		return fmt.Errorf("failed to setup OTel SDK: %v", err)
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := shutdown(shutdownCtx); err != nil {
			slog.Error("failed to shutdown OTel SDK", "err", err)
		}
		shutdownCancel()
	}()

	ctx, startupSpan := observability.StartSpan(ctx, "start up")
	defer startupSpan.End()

	app := &sync{
		schemaPath:            syncconf.SchemaPath(),
		syncDatasetWithPrefix: syncconf.SyncDatasetWithPrefix(),
		remoteURL:             syncconf.RemoteURL(),
		remoteUser:            syncconf.RemoteUser(),
		remotePassword:        syncconf.RemotePassword(),
	}

	app.db, err = postgres.NewPostgresSQLDatabase(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize sda db, due to: %v", err)
	}
	defer func() {
		if err := app.db.Close(); err != nil {
			slog.Warn("failed to close database", slog.Any("error", err))
		}
	}()
	if dbSchemaVersion, err := app.db.SchemaVersion(); err != nil || dbSchemaVersion < 23 {
		return errors.Join(errors.New("database schema v23 is required"), err)
	}

	app.syncC4ghPubKey, err = config.GetC4GHPublicKey(syncconf.SyncC4ghPubKeyPath())
	if err != nil {
		return fmt.Errorf("failed to get sync c4gh pub key from config, due to: %v", err)
	}

	app.archiveC4ghPrivateKey, err = config.GetC4GHKey()
	if err != nil {
		return fmt.Errorf("failed to get c4gh key from config, due to: %v", err)
	}

	app.broker, err = rabbitmq.NewRabbitMQBroker(ctx, brokerconfig.Config())
	if err != nil {
		return fmt.Errorf("failed to initialize mq broker, due to: %v", err)
	}
	defer func() {
		if app.broker == nil {
			return
		}
		if err := app.broker.Close(); err != nil {
			slog.Warn("failed to close broker", slog.Any("error", err))
		}
	}()

	lb, err := locationbroker.NewLocationBroker(app.db)
	if err != nil {
		return fmt.Errorf("failed to initialize location broker, due to: %v", err)
	}
	app.syncWriter, err = storage.NewWriter(ctx, "sync", lb)
	if err != nil {
		return fmt.Errorf("failed to initialize sync writer, due to: %v", err)
	}
	app.archiveReader, err = storage.NewReader(ctx, "archive")
	if err != nil {
		return fmt.Errorf("failed to initialize archive reader, due to: %v", err)
	}

	consumeErr := make(chan error, 1)
	go func() {
		consumeErr <- app.broker.Subscribe(ctx, syncconf.SourceQueue(), app.handleMessage)
	}()
	slog.Info("sync service started")
	startupSpan.End()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	select {
	case sig := <-sigc:
		slog.Info("received signal, shutting down gracefully", slog.String("signal", sig.String()))
		cancel()

		// Subscribe returns once the handler that was running has finished
		// and acked its message; broker.shutdown_grace cancels the handler's
		// context after that long, but the handler decides when it returns.
		// A second signal skips the wait.
		select {
		case err := <-consumeErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("consumer failure during shutdown", slog.Any("error", err))
			}
		case sig := <-sigc:
			slog.Warn("received a second signal, not waiting for the running handler", slog.String("signal", sig.String()))
		}

		return nil
	case err := <-consumeErr:
		if !errors.Is(err, context.Canceled) {
			slog.Error("consumer failure", slog.Any("error", err), slog.String("source-queue", syncconf.SourceQueue()))
			cancel()

			return err
		}

		return nil
	}
}

func (app *sync) handleMessage(ctx context.Context, message *broker.Message) ([]func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, span := observability.StartSpan(ctx, "handleMessage", attribute.String("message-key", message.Key))
	defer span.End()

	operationType, err := schemaFromDatasetOperation(message.Body)
	if err != nil {
		span.Error("failed to parse dataset operation from incoming message", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, fmt.Sprintf("failed to parse dataset operation from incoming message: %v", err))}, nil
	}

	if operationType != "mapping" {
		span.Debug("skipping non dataset mapping operation",
			slog.String("operation", operationType),
		)

		return nil, nil
	}

	if err := schema.ValidateJSON(fmt.Sprintf("%s/dataset-mapping.json", app.schemaPath), message.Body); err != nil {
		span.Error("incoming message validation failed", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, fmt.Sprintf("incoming message validation failed: %v", err))}, nil
	}

	var datasetMapping schema.DatasetMapping
	// we unmarshal the message in the validation step so this is safe to do
	if err := json.Unmarshal(message.Body, &datasetMapping); err != nil {
		span.Error("failed to unmarshal incoming message", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, fmt.Sprintf("failed to unmarshal incoming message: %v", err))}, nil
	}

	span.SetAttributes(attribute.String("dataset-id", datasetMapping.DatasetID))

	if !strings.HasPrefix(datasetMapping.DatasetID, app.syncDatasetWithPrefix) {
		span.Info("external dataset")

		return nil, nil
	}

	for _, fileAccession := range datasetMapping.AccessionIDs {
		if err := app.syncFile(ctx, fileAccession); err != nil {
			// send message to error queue and do not requeue
			// This error message should be handled manually to ensure all files that were not synced are synced once
			// the cause of the failure has been fixed
			return []func(){app.errorQueue(ctx, message, fmt.Sprintf("failed to sync file %s contained in message %s: %v", fileAccession, message.Key, err))}, nil
		}
	}

	if app.remoteURL == "" {
		return nil, nil
	}

	if err := app.sendHTTPNotification(ctx, datasetMapping); err != nil {
		span.Error("failed to send http sync notification", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, fmt.Sprintf("failed to send http sync notification: %v", err))}, nil
	}

	return nil, nil
}

func (app *sync) syncFile(ctx context.Context, accessionID string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, span := observability.StartSpan(ctx, "syncFile", attribute.String("accession", accessionID))
	defer span.End()

	inboxPath, err := app.db.GetInboxPath(ctx, accessionID)
	if err != nil {
		return fmt.Errorf("failed to get inbox path, reason: %w", err)
	}

	archivePath, archiveLocation, err := app.db.GetArchivePathAndLocation(ctx, accessionID)
	if err != nil {
		return fmt.Errorf("failed to get archive path and location, reason: %w", err)
	}

	fileSize, err := app.archiveReader.GetFileSize(ctx, archiveLocation, archivePath)
	if err != nil {
		return fmt.Errorf("failed to get file size from archive storage, location: %s, path: %s, reason: %w", archiveLocation, archivePath, err)
	}

	file, err := app.archiveReader.NewFileReader(ctx, archiveLocation, archivePath)
	if err != nil {
		return fmt.Errorf("failed to read file from archive storage, location: %s, path: %s, reason: %w", archiveLocation, archivePath, err)
	}
	defer func() {
		_ = file.Close()
	}()

	header, err := app.db.GetHeaderByAccessionID(ctx, accessionID)
	if err != nil {
		return fmt.Errorf("failed to get header from db, reason: %w", err)
	}

	newHeader, err := reEncryptHeader(header, *app.archiveC4ghPrivateKey, [][chacha20poly1305.KeySize]byte{*app.syncC4ghPubKey})
	if err != nil {
		return fmt.Errorf("failed to reencrypt header, reason: %w", err)
	}

	contentReader, contentWriter := io.Pipe()
	defer func() {
		_ = contentReader.Close()
	}()

	go func() {
		defer func() {
			_ = contentWriter.Close()
		}()
		if _, err := contentWriter.Write(newHeader); err != nil {
			_ = contentWriter.CloseWithError(fmt.Errorf("failed to write header, reason: %w", err))

			return
		}
		if copiedSize, err := io.Copy(contentWriter, file); err != nil {
			_ = contentWriter.CloseWithError(fmt.Errorf("failed to write file content, reason: %w", err))
		} else if copiedSize != fileSize {
			_ = contentWriter.CloseWithError(errors.New("copied size does not match file size"))
		}
	}()

	_, err = app.syncWriter.WriteFile(ctx, inboxPath, contentReader)
	if err != nil {
		return fmt.Errorf("failed to upload file to storage, reason: %w", err)
	}

	return nil
}

func (app *sync) buildSyncDatasetJSON(ctx context.Context, datasetMapping schema.DatasetMapping) ([]byte, error) {
	var dataset = schema.SyncDataset{
		DatasetID: datasetMapping.DatasetID,
	}

	for _, ID := range datasetMapping.AccessionIDs {
		data, err := app.db.GetSyncData(ctx, ID)
		if err != nil {
			return nil, err
		}
		datasetFile := schema.DatasetFiles{
			FilePath: data.FilePath,
			FileID:   ID,
			ShaSum:   data.Checksum,
		}
		dataset.DatasetFiles = append(dataset.DatasetFiles, datasetFile)
		dataset.User = data.User
	}

	datasetJSON, err := json.Marshal(dataset)
	if err != nil {
		return nil, err
	}

	return datasetJSON, nil
}

func (app *sync) sendHTTPNotification(ctx context.Context, datasetMapping schema.DatasetMapping) error {
	ctx, span := observability.StartSpan(ctx, "sendHTTPNotification")
	defer span.End()

	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}

	payload, err := app.buildSyncDatasetJSON(ctx, datasetMapping)
	if err != nil {
		span.Error("failed to build SyncDatasetJSON", err)

		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.remoteURL, bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if app.remoteUser != "" && app.remotePassword != "" {
		req.SetBasicAuth(app.remoteUser, app.remotePassword)
	}
	resp, err := client.Do(req) // #nosec G704 host originates from configuration
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", resp.Status)
	}

	return nil
}

func (app *sync) errorQueue(ctx context.Context, originMessage *broker.Message, errorQueueReason string) func() {
	return func() {
		// Using context.WithoutCancel as this will run as a callback func after handleMessage ctx is canceled, but keeping context to start span under it
		ctx, span := observability.StartSpan(context.WithoutCancel(ctx), "errorQueue", attribute.String("error-queue-reason", errorQueueReason))
		defer span.End()

		if originMessage.Headers == nil {
			originMessage.Headers = make(map[string]any)
		}
		originMessage.Headers["error-queue-reason"] = errorQueueReason
		if err := app.broker.Publish(ctx, "error", *originMessage); err != nil {
			span.Error("failed to publish to error queue", err)
		}
	}
}

// schemaFromDatasetOperation returns the operation done with dataset supplied in body of the message
func schemaFromDatasetOperation(body []byte) (string, error) {
	message := make(map[string]any)
	err := json.Unmarshal(body, &message)
	if err != nil {
		return "", err
	}

	datasetMessageType, ok := message["type"]
	if !ok {
		return "", errors.New("malformed message, dataset message type is missing")
	}

	datasetOpsType, ok := datasetMessageType.(string)
	if !ok {
		return "", errors.New("could not cast operation attribute to string")
	}

	return datasetOpsType, nil
}
