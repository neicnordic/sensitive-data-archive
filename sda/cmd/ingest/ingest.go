// The ingest service accepts messages for files uploaded to the inbox,
// registers the files in the database with their headers, and stores them
// header-stripped in the archive storage.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/neicnordic/crypt4gh/keys"
	"github.com/neicnordic/crypt4gh/model/headers"
	"github.com/neicnordic/crypt4gh/streaming"
	ingestconf "github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/ingest/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/brokerconfig/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database/postgres"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/helper"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/schema"
	brokerv2 "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2/rabbitmq"
	configv2 "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/config/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/locationbroker"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/storageerrors"
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/attribute"
)

// cleanupTimeout bounds the removal of a freshly written archive object after a failed ingest.
const cleanupTimeout = 30 * time.Second

// maxHeaderBytes caps how much of an upload ReadHeader may buffer. It is far
// above any real crypt4gh header but stops a crafted header length from making
// the library read the whole upload into memory.
const maxHeaderBytes = 16 << 20

type Ingest struct {
	ArchiveWriter      storage.Writer
	BackupWriter       storage.Writer
	ArchiveReader      storage.Reader
	ArchiveKeyList     []*[32]byte
	db                 database.Database
	InboxReader        storage.Reader
	InboxProjectConfig helper.InboxProjectConfig
	Broker             brokerv2.Broker
}

type decryptResult struct {
	keyHash    string
	hash       hash.Hash
	teedReader io.Reader
	header     []byte
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var err error
	app := Ingest{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err = configv2.Load(); err != nil {
		return fmt.Errorf("failed to load config: %v", err)
	}

	shutdown, err := observability.SetupOTelSDK(ctx, "sda-ingest")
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

	app.InboxProjectConfig, err = config.LoadInboxProjectConfig()
	if err != nil {
		return fmt.Errorf("failed to load inbox project config: %v", err)
	}

	app.db, err = postgres.NewPostgresSQLDatabase(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize sda db: %v", err)
	}
	defer app.db.Close()
	if dbSchemaVersion, err := app.db.SchemaVersion(); err != nil || dbSchemaVersion < 23 {
		return errors.Join(errors.New("database schema v23 is required"), err)
	}

	app.Broker, err = rabbitmq.NewRabbitMQBroker(ctx, brokerconfig.Config())
	if err != nil {
		return fmt.Errorf("failed to initialize mq broker: %v", err)
	}

	defer func() {
		if app.Broker == nil {
			return
		}
		if err := app.Broker.Close(); err != nil {
			slog.Error("could not close broker", "error", err)
		}
	}()

	app.ArchiveKeyList, err = config.GetC4GHprivateKeys()
	if err != nil || len(app.ArchiveKeyList) == 0 {
		return errors.New("no C4GH private keys configured")
	}
	if err := app.registerC4GHKey(ctx); err != nil {
		return fmt.Errorf("failed to register c4gh key: %v", err)
	}
	storageLocationBroker, err := locationbroker.NewLocationBroker(app.db)
	if err != nil {
		return fmt.Errorf("failed to initialize location broker: %v", err)
	}
	app.ArchiveWriter, err = storage.NewWriter(ctx, "archive", storageLocationBroker)
	if err != nil {
		return fmt.Errorf("failed to initialize archive writer: %v", err)
	}
	app.ArchiveReader, err = storage.NewReader(ctx, "archive")
	if err != nil {
		return fmt.Errorf("failed to initialize archive reader: %v", err)
	}
	app.InboxReader, err = storage.NewReader(ctx, "inbox")
	if err != nil {
		return fmt.Errorf("failed to initialize inbox reader: %v", err)
	}

	backupWriter, err := storage.NewWriter(ctx, "backup", storageLocationBroker)
	if err != nil && !errors.Is(err, storageerrors.ErrorNoValidWriter) {
		return fmt.Errorf("failed to initialize backup writer: %v", err)
	}
	if backupWriter != nil {
		slog.Info("backup writer initialized, will clean cancelled files from backup storage")
		app.BackupWriter = backupWriter
	} else {
		slog.Info("no backup writer initialized, will NOT clean cancelled files from backup storage")
	}

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	consumeErr := make(chan error, 1)
	go func() {
		consumeErr <- app.Broker.Subscribe(ctx, ingestconf.SourceQueue(), app.handleMessage)
	}()
	slog.Info("ingest service started")
	startupSpan.End()

	select {
	case sig := <-sigc:
		slog.Info("received signal, shutting down gracefully", "signal", sig)
		cancel()

		// Subscribe returns once the handler that was running has finished
		// and acked its message; broker.shutdown_grace cancels the handler's
		// context after that long, but the handler decides when it returns.
		// A second signal skips the wait.
		select {
		case err := <-consumeErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("consumer failure during shutdown", "error", err)
			}
		case sig := <-sigc:
			slog.Warn("received a second signal, not waiting for the running handler", "signal", sig)
		}

		return nil
	case err := <-consumeErr:
		if !errors.Is(err, context.Canceled) {
			slog.Error("consumer failure", "error", err, "source-queue", ingestconf.SourceQueue())
			cancel()

			return err
		}

		return nil
	}
}

func (app *Ingest) handleMessage(ctx context.Context, message *brokerv2.Message) ([]func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, span := observability.StartSpan(ctx, "handleMessage", attribute.String("message-key", message.Key))
	defer span.End()

	if err := schema.ValidateJSON(fmt.Sprintf("%s/ingestion-trigger.json", ingestconf.SchemaPath()), message.Body); err != nil {
		span.Error("could not validate message", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, "could not validate message")}, nil
	}

	var ingestionTrigger schema.IngestionTrigger

	if err := json.Unmarshal(message.Body, &ingestionTrigger); err != nil {
		span.Error("could not unmarshal message", err)

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, "could not unmarshal message")}, nil
	}
	span.Info("received work", slog.String("filepath", ingestionTrigger.FilePath), slog.String("user", ingestionTrigger.User))

	var callbacks []func()
	var err error
	switch ingestionTrigger.Type {
	case "cancel":
		callbacks, err = app.cancelFile(ctx, message.Key, message)
	case "ingest":
		callbacks, err = app.ingestFile(ctx, message.Key, ingestionTrigger.FilePath, ingestionTrigger.User, ingestconf.ArchivedQueue(), message)
	default:
		span.Warn("unknown ingest type", slog.String("type", ingestionTrigger.Type), slog.String("filepath", ingestionTrigger.FilePath), slog.String("user", ingestionTrigger.User))

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, "unknown ingest type")}, nil
	}

	return callbacks, err
}

func (app *Ingest) registerC4GHKey(ctx context.Context) error {
	h, err := app.db.ListKeyHashes(ctx)
	if err != nil {
		return err
	}
	if len(h) == 0 {
		for num, key := range app.ArchiveKeyList {
			publicKey := keys.DerivePublicKey(*key)
			if err := app.db.AddKeyHash(ctx, hex.EncodeToString(publicKey[:]), fmt.Sprintf("bootstrapped key: %d", num)); err != nil {
				return err
			}
		}
	}

	return nil
}

func (app *Ingest) cancelFile(ctx context.Context, fileID string, message *brokerv2.Message) ([]func(), error) {
	ctx, span := observability.StartSpan(ctx, "cancelFile", attribute.String("file-id", fileID))
	defer span.End()

	fileExistsInDataset, err := app.db.IsFileInDataset(ctx, fileID)
	if err != nil {
		// requeue message as db error is not expected and should succeed on retries
		return nil, fmt.Errorf("failed to query db: %v", err)
	}

	if fileExistsInDataset {
		span.Warn("cannot cancel file as it has been added to a dataset")

		reason := "cannot cancel file: already added to a dataset"
		// send message to error queue, set file error event, and do not requeue
		return []func(){app.errorQueue(ctx, message, reason), app.setErrorEvent(ctx, reason, message)}, nil
	}

	archiveData, err := app.db.GetArchived(ctx, fileID)
	if err != nil {
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	if archiveData == nil {
		span.Warn("file not found in archive, skipping")

		return nil, nil
	}

	if archiveData.Location != "" {
		if err := app.ArchiveWriter.RemoveFile(ctx, archiveData.Location, archiveData.FilePath); err != nil {
			// Just log error and continue as this should not block updating the db
			span.Warn("failed to remove file with from archive", slog.Any("error", err))
		}
	}

	if app.BackupWriter != nil && archiveData.BackupFilePath != "" && archiveData.BackupLocation != "" {
		if err := app.BackupWriter.RemoveFile(ctx, archiveData.BackupLocation, archiveData.BackupFilePath); err != nil {
			// Just log error and continue as this should not block updating the db
			span.Warn("failed to remove file with backup", slog.Any("error", err))
		}
	}

	tx, err := app.db.BeginTransaction(ctx)
	if err != nil {
		span.Error("failed to begin transaction", err)
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			span.Error("failed to rollback transaction", err)
		}
	}()

	if err := tx.CancelFile(ctx, fileID, string(message.Body)); err != nil {
		span.Error("failed to cancel file", err)
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		span.Error("failed to commit transaction", err)
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	span.Info("file cancelled successfully")

	return nil, nil
}

func (app *Ingest) ingestFile(ctx context.Context, fileID, filePath, user, archivedQueue string, message *brokerv2.Message) ([]func(), error) {
	ctx, span := observability.StartSpan(ctx, "ingestFile",
		attribute.String("file-id", fileID),
		attribute.String("file-path", filePath),
		attribute.String("user", user),
	)
	defer span.End()

	status, err := app.db.GetFileStatus(ctx, fileID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		span.Error("could not get file status for file", err)
		// requeue message as db error(other than sql.ErrNoRows) is not expected and should succeed on retries
		return nil, err
	}

	submissionLocation, err := app.db.GetSubmissionLocation(ctx, fileID)
	if err != nil {
		span.Error("failed to get submission location for file", err)
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	switch status {
	case "uploaded", "disabled":

	case "removed":
		reason := "file is removed, cannot ingest"
		span.Error(reason, nil)

		// Publish to error queue so the message can be analyzed and not silently dropped.
		return []func(){app.errorQueue(ctx, message, "file is removed, cannot ingest")}, nil

	case "":
		// Catch all for implementations inbox uploading that does not register the file in the DB, e.g. for those not using S3inbox or sftpInbox
		// Since we dont have the submission location in storage, we need to look through all configured storage locations.

		// message.Key is the broker correlation-id, not the submission path; use the trigger's
		// filePath and resolve it to the physical inbox path before locating it.
		submissionLocation, err = app.InboxReader.FindFile(ctx, helper.ResolveInboxPath(filePath, user, app.InboxProjectConfig))
		if err != nil {
			span.Error("failed to find submission location for file", err)

			if errors.Is(err, storageerrors.ErrorFileNotFoundInLocation) {
				// send message to error queue and do not requeue
				return []func(){app.errorQueue(ctx, message, "failed to find submission location for file")}, nil
			}

			return nil, err
		}

		tx, err := app.db.BeginTransaction(ctx)
		if err != nil {
			slog.Error("failed to begin transaction", "error", err, "file-id", fileID)
			// requeue message as db error is not expected and should succeed on retries
			return nil, err
		}
		defer func() {
			if err := tx.Rollback(); err != nil {
				slog.Error("failed to rollback transaction", "error", err, "file-id", fileID)
			}
		}()

		// Store the anonymized submission path (filePath), not the correlation-id, so the mapper can resolve it back on cleanup.
		fileID, err = tx.RegisterFile(ctx, &fileID, submissionLocation, filePath, user)
		if err != nil {
			span.Error("failed to register file", err)

			return nil, err
		}
		// The file is present in the inbox, so it is also "uploaded". This is committed together
		// with the registration so a message that is requeued after the commit is retried like
		// any pre-registered file, instead of being rejected as "registered" (a state s3inbox
		// uses for uploads still in progress).
		if err := tx.UpdateFileEventLog(ctx, fileID, "uploaded", "ingest", "{}", string(message.Body)); err != nil {
			slog.Error("failed to update file event log", "error", err, "file-id", fileID)

			return nil, err
		}
		// File is now registered; fall through to read + decrypt + archive in a single pass, the same
		// way a pre-registered "uploaded" file is handled. Returning here would leave a non-s3inbox
		// upload stuck at "uploaded", so verify never runs.
		if err := tx.Commit(); err != nil {
			slog.Error("failed to commit transaction for register file action", "error", err, "file-id", fileID)
			// requeue message as db error is not expected and should succeed on retries
			return nil, err
		}

	default:
		span.Warn("received ingestion trigger for file with unexpected status", slog.String("status", status))

		// send message to error queue and do not requeue
		return []func(){app.errorQueue(ctx, message, "unexpected file status for ingest trigger")}, nil
	}

	if submissionLocation == "" {
		err := errors.New("file submission location not known")
		span.Error("failed to ingest file", err)
		// send message to error queue, set file event log, and do not requeue
		return []func(){app.errorQueue(ctx, message, err.Error()), app.setErrorEvent(ctx, err.Error(), message)}, nil
	}

	sourceReader, err := app.InboxReader.NewFileReader(ctx, submissionLocation, helper.ResolveInboxPath(filePath, user, app.InboxProjectConfig))
	if err != nil {
		switch {
		case errors.Is(err, storageerrors.ErrorFileNotFoundInLocation) ||
			errors.Is(err, storageerrors.ErrorInvalidLocation) ||
			errors.Is(err, storageerrors.ErrorNoEndpointConfiguredForLocation):
			span.Error("failed to ingest file", err, slog.String("submission-location", submissionLocation))
			// send message to error queue, set file event log, and do not requeue
			return []func(){app.errorQueue(ctx, message, err.Error()), app.setErrorEvent(ctx, err.Error(), message)}, nil
		default:
			span.Warn("failed to read file", slog.Any("error", err), slog.String("submission-location", submissionLocation))
			// requeue message as inbox error is not expected and should succeed on retries
			return nil, err
		}
	}
	defer func() {
		_ = sourceReader.Close()
	}()

	dr, err := app.decrypt(sourceReader)
	if err != nil {
		span.Error("failed ingestion during decrypt and archive", err)
		// send message to error queue, set file event log, and do not requeue
		return []func(){app.errorQueue(ctx, message, err.Error()), app.setErrorEvent(ctx, err.Error(), message)}, nil
	}

	location, err := app.ArchiveWriter.WriteFile(ctx, fileID, dr.teedReader)
	if err != nil {
		span.Warn("failed to write file to the archive storage", slog.Any("error", err))

		return nil, err
	}

	// From here until the commit is attempted the archive holds an object without a database
	// record. Remove it before the message is requeued, otherwise a retry that lands in
	// another bucket (storage/v2 rotation) leaves an orphan behind. Once Commit has been
	// called the outcome is unknown (Postgres may have committed even if the reply was lost),
	// so the object is kept: an orphan is recoverable, a dangling database record is not.
	// The cleanup runs on a context that survives shutdown, bounded so a hung storage
	// endpoint can not block the handler from returning.
	commitAttempted := false
	defer func() {
		if commitAttempted {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := app.ArchiveWriter.RemoveFile(cleanupCtx, location, fileID); err != nil {
			slog.Error("failed to remove file from archive during rollback", "error", err, "file-id", fileID, "location", location)
		}
	}()

	// Storage I/O stays outside the transaction so a slow backend cannot exceed
	// idle_in_transaction_session_timeout.
	fileSize, err := app.ArchiveReader.GetFileSize(ctx, location, fileID)
	if err != nil {
		span.Warn("failed to archive file", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries

		return nil, err
	}

	checksum := fmt.Sprintf("%x", dr.hash.Sum(nil))

	tx, err := app.db.BeginTransaction(ctx)
	if err != nil {
		span.Warn("failed to begin transaction", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			span.Error("failed to rollback transaction", err)
		}
	}()

	if err := tx.UpdateFileEventLog(ctx, fileID, "submitted", "ingest", "{}", string(message.Body)); err != nil {
		span.Warn("failed to update file event log", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries

		return nil, err
	}

	if err := tx.SetKeyHash(ctx, dr.keyHash, fileID); err != nil {
		span.Warn("failed to set file key hash", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	if err := tx.StoreHeader(ctx, dr.header, fileID); err != nil {
		span.Warn("failed to store header", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	if err := app.finalizeDatabaseRecords(ctx, tx, fileID, location, fileSize, checksum, message); err != nil {
		span.Warn("failed to finalize database records", slog.Any("error", err))
		// requeue message as db error is not expected and should succeed on retries
		return nil, err
	}

	commitAttempted = true
	if err := tx.Commit(); err != nil {
		span.Error("failed to commit transaction for ingest action", err)
		// requeue message as broker error is not expected and should succeed on retries
		return nil, err
	}

	// We need to send message after the commit, since there is a race condition where verify would consume and start processing the message before the commit is actioned.
	// If notifyArchived fails we can not requeue the message as the db transaction has already been commited. Failure here would require manual intervertion.
	if err := app.notifyArchived(ctx, fileID, filePath, user, checksum, archivedQueue, message); err != nil {
		span.Error("failed to notify archived", err)

		// send message to error queue, set file event log, and do not requeue
		return []func(){app.errorQueue(ctx, message, err.Error()), app.setErrorEvent(ctx, err.Error(), message)}, nil
	}

	span.Info("file ingested successfully")

	return nil, nil
}

func (app *Ingest) decrypt(source io.ReadCloser) (result decryptResult, err error) {
	// crypt4gh before v1.15.2 panicked on a malformed header packet. The library
	// now returns an error, but keep the recover so a future parser panic fails
	// this one message to the error queue instead of crashing ingest and
	// crash-looping on the redelivered message.
	defer func() {
		if r := recover(); r != nil {
			result = decryptResult{}
			err = fmt.Errorf("panic while parsing crypt4gh header: %v", r)
		}
	}()

	fileHash := sha256.New()
	teedReader := io.TeeReader(source, fileHash)
	var headerBuf bytes.Buffer
	headerTee := io.TeeReader(teedReader, &headerBuf)

	header, err := headers.ReadHeader(io.LimitReader(headerTee, maxHeaderBytes))
	if err != nil {
		return decryptResult{}, fmt.Errorf("failed to parse crypt4gh header: %v", err)
	}

	var validKey *[32]byte
	for _, key := range app.ArchiveKeyList {
		if _, err := streaming.NewCrypt4GHReader(bytes.NewReader(header), *key, nil); err == nil {
			validKey = key

			break
		}
	}

	if validKey == nil {
		return decryptResult{}, errors.New("no valid keys found to decrypt file")
	}

	publicKey := keys.DerivePublicKey(*validKey)
	keyHash := hex.EncodeToString(publicKey[:])

	return decryptResult{keyHash: keyHash, hash: fileHash, teedReader: teedReader, header: header}, err
}

func (app *Ingest) finalizeDatabaseRecords(ctx context.Context, tx database.Transaction, fileID, location string, fileSize int64, checksum string, message *brokerv2.Message) error {
	fileInfo := new(database.FileInfo)
	fileInfo.Path = fileID
	fileInfo.Size = fileSize
	fileInfo.UploadedChecksum = checksum

	if err := tx.SetArchived(ctx, location, fileInfo, fileID); err != nil {
		return fmt.Errorf("failed to mark file as archived, file-id: %s: %v", fileID, err)
	}

	if err := tx.UpdateFileEventLog(ctx, fileID, "archived", "ingest", "{}", string(message.Body)); err != nil {
		return fmt.Errorf("failed to update file event log, file-id: %s: %v", fileID, err)
	}

	return nil
}

func (app *Ingest) notifyArchived(ctx context.Context, fileID, filePath, user, checksum, archivedQueue string, message *brokerv2.Message) error {
	msg := schema.IngestionVerification{
		User:               user,
		FilePath:           filePath,
		FileID:             fileID,
		ArchivePath:        fileID,
		EncryptedChecksums: []schema.Checksums{{Type: "sha256", Value: checksum}},
	}

	messageBody, err := json.Marshal(&msg)
	if err != nil {
		return err
	}

	archivedMessage := brokerv2.Message{
		Key:  message.Key,
		Body: messageBody,
	}

	err = schema.ValidateJSON(fmt.Sprintf("%s/ingestion-verification.json", ingestconf.SchemaPath()), messageBody)
	if err != nil {
		return fmt.Errorf("could not validate message: %w", err)
	}

	return app.Broker.Publish(ctx, archivedQueue, archivedMessage)
}

func (app *Ingest) setErrorEvent(ctx context.Context, details string, message *brokerv2.Message) func() {
	// Ignore if ctx is cancelled as this callback func will execute after context have been cancelled
	// But we want same context to spawn the spans under the parent span.
	ctx = context.WithoutCancel(ctx)

	return func() {
		ctx, span := observability.StartSpan(ctx, "setErrorEvent", attribute.String("message-key", message.Key))
		defer span.End()

		detailsMap := map[string]string{
			"error": details,
		}

		detailsJSON, err := json.Marshal(detailsMap)
		if err != nil {
			span.Error("failed to marshal details to JSON", err)
			detailsJSON = []byte("{}")
		}
		if err := app.db.UpdateFileEventLog(ctx, message.Key, "error", "ingest", string(detailsJSON), string(message.Body)); err != nil {
			span.Error("failed to set file event log error event", err)
		}
	}
}

func (app *Ingest) errorQueue(ctx context.Context, originMessage *brokerv2.Message, errorQueueReason string) func() {
	// Ignore if ctx is cancelled as this callback func will execute after context have been cancelled
	// But we want same context to spawn the spans under the parent span.
	ctx = context.WithoutCancel(ctx)

	return func() {
		ctx, span := observability.StartSpan(ctx, "errorQueue", attribute.String("message-key", originMessage.Key), attribute.String("reason", errorQueueReason))
		defer span.End()

		if originMessage.Headers == nil {
			originMessage.Headers = make(map[string]any)
		}
		originMessage.Headers["error-queue-reason"] = errorQueueReason
		if err := app.Broker.Publish(ctx, "error", *originMessage); err != nil {
			span.Error("failed to publish to error queue", err)

			return
		}
		span.Info("published message to error queue")
	}
}
