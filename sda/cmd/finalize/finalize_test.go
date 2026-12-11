package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/neicnordic/crypt4gh/keys"
	"github.com/neicnordic/crypt4gh/streaming"
	appconf "github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/finalize/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/schema"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/mocks"
	broker "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type TestSuite struct {
	suite.Suite
	app Finalize

	mockArchiveReader *mocks.MockReader
	mockBackupWriter  *mocks.MockWriter
	mockDB            *mocks.MockDatabase
	mockBroker        *mocks.MockBroker

	publicKey, privateKey [32]byte
}

func TestConfigTestSuite(t *testing.T) {
	suite.Run(t, new(TestSuite))
}

func (ts *TestSuite) SetupSuite() {
	var err error
	ts.publicKey, ts.privateKey, err = keys.GenerateKeyPair()
	if err != nil {
		ts.FailNow("failed to create private c4gh key")
	}
	viper.Set("log.level", "debug")
	appconf.SetSchemaPath("../../schemas/isolated/")
}

func (ts *TestSuite) SetupTest() {
	ts.mockArchiveReader = &mocks.MockReader{}
	ts.mockBackupWriter = &mocks.MockWriter{}
	ts.mockDB = &mocks.MockDatabase{}
	ts.mockBroker = &mocks.MockBroker{}

	ts.app.archiveReader = ts.mockArchiveReader
	ts.app.backupWriter = ts.mockBackupWriter
	ts.app.db = ts.mockDB
	ts.app.broker = ts.mockBroker
}

func (ts *TestSuite) TearDownTest() {
	ts.mockDB.AssertExpectations(ts.T())
	ts.mockArchiveReader.AssertExpectations(ts.T())
	ts.mockBackupWriter.AssertExpectations(ts.T())
	ts.mockBroker.AssertExpectations(ts.T())
}

func createMessage(filePath, userName, accession, messageKey string) *broker.Message {
	body := schema.IngestionAccession{
		Type:        "accession",
		FilePath:    filePath,
		User:        userName,
		AccessionID: accession,
		DecryptedChecksums: []schema.Checksums{
			{Type: "sha256", Value: "82E4e60e7beb3db2e06A00a079788F7d71f75b61a4b75f28c4c942703dabb6d6"},
		},
	}
	bodyJSON, _ := json.Marshal(body)

	return &broker.Message{Key: messageKey, Body: bodyJSON}
}
func (ts *TestSuite) encryptBytes(in []byte) ([]byte, []byte) {
	contentBuf := &bytes.Buffer{}

	sha256hash := sha256.New()
	mr := io.MultiWriter(contentBuf, sha256hash)

	crypt4GHWriter, err := streaming.NewCrypt4GHWriter(mr, ts.privateKey, [][32]byte{ts.publicKey}, nil)
	if err != nil {
		ts.FailNow("failed to create crypt4gh writer")
	}
	defer func() {
		_ = crypt4GHWriter.Close()
	}()
	if _, err := io.Copy(crypt4GHWriter, bytes.NewReader(in)); err != nil {
		ts.FailNow("failed to write to crypt4gh writer")
	}

	return contentBuf.Bytes(), sha256hash.Sum(nil)
}

func (ts *TestSuite) TestBackupFile() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockArchiveReader.On("NewFileReader", "archive_test_location", fileID).Return(encryptedContent, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once()
	fileWritten := ts.mockBackupWriter.On("WriteFile", fileID, encryptedContent).Return("backup_test_location", nil).Once()
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(len(encryptedContent)),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("Commit").Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("Rollback").Return(nil).Once().NotBefore(fileWritten)
	backedUp := ts.mockDB.On("SetBackedUp", "backup_test_location", mock.Anything, fileID).Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil).Once().NotBefore(backedUp)
	ts.mockDB.On("UpdateFileEventLog", fileID, "backed up", "finalize", mock.Anything, mock.Anything).Return(nil).Once().NotBefore(fileWritten)

	_, err := ts.app.backupFile(context.Background(), message)
	assert.Equal(ts.T(), nil, err)
}

// A commit error does not prove the transaction was rolled back, so the backup object must
// be kept: a retry trusts the recorded backup location and skips the copy.
func (ts *TestSuite) TestBackupFile_CommitFailureKeepsBackupObject() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockArchiveReader.On("NewFileReader", "archive_test_location", fileID).Return(encryptedContent, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once()
	ts.mockBackupWriter.On("WriteFile", fileID, encryptedContent).Return("backup_test_location", nil).Once()
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(len(encryptedContent)),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()
	ts.mockDB.On("SetBackedUp", "backup_test_location", mock.Anything, fileID).Return(nil).Once()
	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil).Once()
	ts.mockDB.On("UpdateFileEventLog", fileID, "backed up", "finalize", mock.Anything, mock.Anything).Return(nil).Once()
	ts.mockDB.On("Commit").Return(errors.New("connection lost while waiting for commit reply")).Once()

	_, err := ts.app.backupFile(context.Background(), message)
	assert.Error(ts.T(), err)
	ts.mockBackupWriter.AssertNotCalled(ts.T(), "RemoveFile", mock.Anything, mock.Anything)
}

// A cancel that is committed while the backup is copied is seen under the row lock taken by
// SetBackedUp. The file must not be marked as backed up and the copy is removed.
func (ts *TestSuite) TestBackupFile_CancelledDuringCopy() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockArchiveReader.On("NewFileReader", "archive_test_location", fileID).Return(encryptedContent, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once()
	fileWritten := ts.mockBackupWriter.On("WriteFile", fileID, encryptedContent).Return("backup_test_location", nil).Once()
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(len(encryptedContent)),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()
	backedUp := ts.mockDB.On("SetBackedUp", "backup_test_location", mock.Anything, fileID).Return(nil).Once()
	ts.mockDB.On("GetFileStatus", fileID).Return("disabled", nil).Once().NotBefore(backedUp)
	ts.mockBackupWriter.On("RemoveFile", "backup_test_location", fileID).Return(nil).Once().NotBefore(fileWritten)

	_, err := ts.app.backupFile(context.Background(), message)
	assert.ErrorIs(ts.T(), err, errFileCancelled)
	ts.mockDB.AssertNotCalled(ts.T(), "Commit")
	ts.mockDB.AssertNotCalled(ts.T(), "UpdateFileEventLog", fileID, "backed up", "finalize", mock.Anything, mock.Anything)
}

func (ts *TestSuite) TestBackupFile_DBFailureAfterWrite() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockArchiveReader.On("NewFileReader", "archive_test_location", fileID).Return(encryptedContent, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once()
	fileWritten := ts.mockBackupWriter.On("WriteFile", fileID, encryptedContent).Return("backup_test_location", nil).Once()
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(len(encryptedContent)),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("Rollback").Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("SetBackedUp", "backup_test_location", mock.Anything, fileID).Return(errors.New("failure")).Once().NotBefore(fileWritten)
	ts.mockBackupWriter.On("RemoveFile", "backup_test_location", fileID).Return(nil).Once().NotBefore(fileWritten)

	_, err := ts.app.backupFile(context.Background(), message)
	assert.Error(ts.T(), err)
}

func (ts *TestSuite) TestBackupFile_UnexpectedFileSizeInArchive() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)

	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(2),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(1), nil).Once()

	ts.mockBroker.On("Publish", "error", mock.MatchedBy(func(msg broker.Message) bool {
		return msg.Headers != nil && msg.Headers["error-queue-reason"] == ErrorUnexpectedFileSizeInArchive.Error()
	})).Return(nil).Once()

	callbacks, err := ts.app.backupFile(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err)
}

func (ts *TestSuite) TestSetAccession_WithBackup_UnexpectedFileSizeInArchive() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("", nil).Once()

	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(2),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(1), nil).Once()

	ts.mockBroker.On("Publish", "error", mock.MatchedBy(func(msg broker.Message) bool {
		return msg.Headers != nil && msg.Headers["error-queue-reason"] == ErrorUnexpectedFileSizeInArchive.Error()
	})).Return(nil).Once()

	callbacks, err := ts.app.setAccession(context.Background(), &content, message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err)
}

func (ts *TestSuite) TestHandleMessage_disabled() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"

	ts.mockDB.On("GetFileStatus", fileID).Return("disabled", nil).Once()

	message := createMessage(filePath, userName, accession, fileID)
	_, err := ts.app.handleMessage(context.Background(), message)
	assert.Equal(ts.T(), nil, err)
}

func (ts *TestSuite) TestHandleMessage_ready() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"

	ts.mockDB.On("GetFileStatus", fileID).Return("ready", nil).Once()
	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil).Once()

	message := createMessage(filePath, userName, accession, fileID)
	_, err := ts.app.handleMessage(context.Background(), message)
	assert.Equal(ts.T(), nil, err)
}

func (ts *TestSuite) TestHandleMessage_other() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil).Once()

	message := createMessage(filePath, userName, accession, fileID)
	_, err := ts.app.handleMessage(context.Background(), message)
	assert.Equal(ts.T(), "file is not verified yet, aborting work", err.Error())
}

func (ts *TestSuite) TestHandleMessage_missing() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"

	ts.mockDB.On("GetFileStatus", fileID).Return("", sql.ErrNoRows).Once()

	message := createMessage(filePath, userName, accession, fileID)
	callback, err := ts.app.handleMessage(context.Background(), message)
	assert.NoError(ts.T(), err)
	assert.NotNil(ts.T(), callback)
}

func (ts *TestSuite) TestSetAccession_duplicate() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("duplicate", nil).Once()

	_, err := ts.app.setAccession(context.Background(), &content, message)
	assert.Equal(ts.T(), nil, err)
}

func (ts *TestSuite) TestSetAccession_ok() {
	ts.app.archiveReader = nil
	ts.app.backupWriter = nil

	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("Commit").Return(nil).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()
	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("", nil).Once()
	accessionSet := ts.mockDB.On("SetAccessionID", accession, fileID).Return(nil).Once()
	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil).Once().NotBefore(accessionSet)
	ts.mockDB.On("UpdateFileEventLog", fileID, "ready", "finalize", mock.Anything, mock.Anything).Return(nil).Once()

	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil).Once()

	_, err := ts.app.setAccession(context.Background(), &content, message)
	assert.Equal(ts.T(), nil, err)
}

// With backup storage configured the backup commits in its own transaction, and the
// accession transaction must not open before that commit.
func (ts *TestSuite) TestSetAccession_withBackup() {
	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("", nil).Once()
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath: fileID,
		FileSize: int64(len(encryptedContent)),
		Location: "archive_test_location",
	}, nil).Once()
	ts.mockArchiveReader.On("NewFileReader", "archive_test_location", fileID).Return(encryptedContent, nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once()
	fileWritten := ts.mockBackupWriter.On("WriteFile", fileID, encryptedContent).Return("backup_test_location", nil).Once()

	backupBegun := ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("SetBackedUp", "backup_test_location", mock.Anything, fileID).Return(nil).Once().NotBefore(backupBegun)
	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil).Once().NotBefore(backupBegun)
	ts.mockDB.On("UpdateFileEventLog", fileID, "backed up", "finalize", mock.Anything, mock.Anything).Return(nil).Once().NotBefore(backupBegun)
	backupCommitted := ts.mockDB.On("Commit").Return(nil).Once().NotBefore(backupBegun)

	accessionBegun := ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(backupCommitted)
	ts.mockDB.On("SetAccessionID", accession, fileID).Return(nil).Once().NotBefore(accessionBegun)
	ts.mockDB.On("GetFileStatus", fileID).Return("backed up", nil).Once().NotBefore(accessionBegun)
	ts.mockDB.On("UpdateFileEventLog", fileID, "ready", "finalize", mock.Anything, mock.Anything).Return(nil).Once().NotBefore(accessionBegun)
	ts.mockDB.On("Commit").Return(nil).Once().NotBefore(accessionBegun)
	ts.mockDB.On("Rollback").Return(nil).Twice()

	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil).Once()

	_, err := ts.app.setAccession(context.Background(), &content, message)
	assert.Equal(ts.T(), nil, err)
	ts.mockBackupWriter.AssertNotCalled(ts.T(), "RemoveFile", mock.Anything, mock.Anything)
}

// A cancel committed between the backup and the accession transaction is seen under the
// row lock taken by SetAccessionID; the file must not be marked as ready.
func (ts *TestSuite) TestSetAccession_cancelledBeforeReady() {
	ts.app.archiveReader = nil
	ts.app.backupWriter = nil

	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("", nil).Once()
	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()
	accessionSet := ts.mockDB.On("SetAccessionID", accession, fileID).Return(nil).Once()
	ts.mockDB.On("GetFileStatus", fileID).Return("disabled", nil).Once().NotBefore(accessionSet)

	_, err := ts.app.setAccession(context.Background(), &content, message)
	assert.Equal(ts.T(), nil, err)
	ts.mockDB.AssertNotCalled(ts.T(), "Commit")
	ts.mockDB.AssertNotCalled(ts.T(), "UpdateFileEventLog", fileID, "ready", "finalize", mock.Anything, mock.Anything)
	ts.mockBroker.AssertNotCalled(ts.T(), "Publish", mock.Anything, mock.Anything)
}

func (ts *TestSuite) TestSetAccession_same() {
	ts.app.archiveReader = nil
	ts.app.backupWriter = nil

	fileID := uuid.NewString()
	userName := "test-finalize"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)
	accession := "file-asdfg-1234"
	message := createMessage(filePath, userName, accession, fileID)
	var content schema.IngestionAccession
	_ = json.Unmarshal(message.Body, &content)

	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("Commit").Return(nil).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()
	ts.mockDB.On("CheckAccessionIDExists", accession, fileID).Return("same", nil).Once()
	// SetAccessionID is still run to hold the row lock while the status is checked.
	accessionSet := ts.mockDB.On("SetAccessionID", accession, fileID).Return(nil).Once()
	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil).Once().NotBefore(accessionSet)
	ts.mockDB.On("UpdateFileEventLog", fileID, "ready", "finalize", mock.Anything, mock.Anything).Return(nil).Once()

	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil).Once()

	_, err := ts.app.setAccession(context.Background(), &content, message)
	assert.Equal(ts.T(), nil, err)
}
