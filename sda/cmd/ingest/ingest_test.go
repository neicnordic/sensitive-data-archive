package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/neicnordic/crypt4gh/keys"
	"github.com/neicnordic/crypt4gh/model/headers"
	"github.com/neicnordic/crypt4gh/streaming"
	ingestconf "github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/ingest/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/inboxpath"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/mocks"
	broker "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/storageerrors"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/mock"

	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

func TestIngestTestSuite(t *testing.T) {
	suite.Run(t, new(TestSuite))
}

type TestSuite struct {
	suite.Suite
	ingest   Ingest
	userName string

	mockInboxReader       *mocks.MockReader
	mockArchiveReader     *mocks.MockReader
	mockArchiveWriter     *mocks.MockWriter
	mockBackupWriter      *mocks.MockWriter
	mockDB                *mocks.MockDatabase
	mockBroker            *mocks.MockBroker
	publicKey, privateKey [32]byte
}

func (ts *TestSuite) SetupSuite() {
	var err error
	ts.publicKey, ts.privateKey, err = keys.GenerateKeyPair()
	if err != nil {
		ts.FailNow("failed to create private c4gh key")
	}

	ts.ingest.ArchiveKeyList = []*[32]byte{
		&ts.privateKey,
	}

	ingestconf.SetSchemaPath("../../schemas/isolated/")

	ts.userName = "test-ingest"
}

func (ts *TestSuite) SetupTest() {
	ts.mockInboxReader = &mocks.MockReader{}
	ts.mockArchiveReader = &mocks.MockReader{}
	ts.mockArchiveWriter = &mocks.MockWriter{}
	ts.mockBackupWriter = &mocks.MockWriter{}
	ts.mockDB = &mocks.MockDatabase{}
	ts.mockBroker = &mocks.MockBroker{}

	ts.ingest.InboxReader = ts.mockInboxReader
	ts.ingest.ArchiveReader = ts.mockArchiveReader
	ts.ingest.ArchiveWriter = ts.mockArchiveWriter
	ts.ingest.BackupWriter = ts.mockBackupWriter
	ts.ingest.db = ts.mockDB
	ts.ingest.Broker = ts.mockBroker
}

// Every declared expectation must be met, otherwise a cleanup or ordering expectation that
// is never triggered passes silently.
func (ts *TestSuite) TearDownTest() {
	ts.mockInboxReader.AssertExpectations(ts.T())
	ts.mockArchiveReader.AssertExpectations(ts.T())
	ts.mockArchiveWriter.AssertExpectations(ts.T())
	ts.mockBackupWriter.AssertExpectations(ts.T())
	ts.mockDB.AssertExpectations(ts.T())
	ts.mockBroker.AssertExpectations(ts.T())
}

// useProjectCode installs a project-code inbox layout through inboxpath's real entry point, and
// restores the stock layout when the test ends.
func (ts *TestSuite) useProjectCode() {
	ts.T().Cleanup(func() {
		viper.Reset()
		ts.Require().NoError(inboxpath.Load())
	})

	viper.Reset()
	viper.SetConfigType("yaml")
	ts.Require().NoError(viper.ReadConfig(bytes.NewBufferString(
		"inboxpath:\n  project_code: p11\n  project_delimiter: \"-\"\n")))
	ts.Require().NoError(inboxpath.Load())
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

func (ts *TestSuite) TestCancelFile_BaseCase() {
	fileID := uuid.NewString()
	userName := "test-cancel"
	filePath := fmt.Sprintf("/%v/TestCancelMessage.c4gh", userName)

	ts.mockDB.On("IsFileInDataset", fileID).Return(false, nil)
	ts.mockDB.On("GetArchived", fileID).Return(&database.ArchiveData{
		FilePath:       filePath,
		Location:       "archive_unit_test_location",
		FileSize:       1,
		BackupFilePath: fileID,
		BackupLocation: "backup_unit_test_location",
	}, nil)
	ts.mockArchiveWriter.On("RemoveFile", "archive_unit_test_location", filePath).Return(nil)
	ts.mockBackupWriter.On("RemoveFile", "backup_unit_test_location", fileID).Return(nil)
	ts.mockDB.On("BeginTransaction").Return(nil)
	ts.mockDB.On("Commit").Return(nil)
	ts.mockDB.On("Rollback").Return(nil)
	ts.mockDB.On("CancelFile", fileID, mock.Anything).Return(nil)

	message := createMessage("cancel", filePath, userName, fileID)
	_, err := ts.ingest.handleMessage(context.Background(), message)
	assert.Equal(ts.T(), err, nil)
	ts.mockArchiveWriter.AssertNumberOfCalls(ts.T(), "RemoveFile", 1)
	ts.mockBackupWriter.AssertNumberOfCalls(ts.T(), "RemoveFile", 1)
	ts.mockDB.AssertNumberOfCalls(ts.T(), "CancelFile", 1)
}

func (ts *TestSuite) TestCancelFile_NotArchived() {
	fileID := uuid.NewString()
	userName := "test-cancel"
	filePath := fmt.Sprintf("/%v/TestCancelMessage.c4gh", userName)

	ts.mockDB.On("IsFileInDataset", fileID).Return(false, nil)
	ts.mockDB.On("GetArchived", fileID).Return(nil, nil)

	message := createMessage("cancel", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error when canceling file")
}

func (ts *TestSuite) TestIngestFile_StorageWriteFailure() {
	fileID := uuid.NewString()
	userName := "test-ingest-storage-write-failure"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)

	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))
	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil)

	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Return(encryptedContent, nil)
	ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("", errors.New("failed to write file"))

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err, "expected error when ingesting file with archive storage write failure")
	// Nothing was written, so there is nothing to clean up.
	ts.mockArchiveWriter.AssertNotCalled(ts.T(), "RemoveFile", mock.Anything, mock.Anything)
}

func (ts *TestSuite) TestIngestFile_SizeLookupFailureAfterStorageWrite() {
	fileID := uuid.NewString()
	userName := "test-ingest-size-lookup-failure"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil).Once()
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil).Once()
	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))

	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Once().Return(encryptedContent, nil)
	fileWritten := ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(0), errors.New("head request failed")).Once().NotBefore(fileWritten)
	// The size lookup happens before the transaction, so no transaction is opened and the
	// archived object is removed before the message is requeued.
	ts.mockArchiveWriter.On("RemoveFile", "archive_unit_test_location", fileID).Return(nil).Once().NotBefore(fileWritten)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err, "expected error when the archived file size lookup fails")
	ts.mockDB.AssertNotCalled(ts.T(), "BeginTransaction")
	ts.mockArchiveWriter.AssertNumberOfCalls(ts.T(), "RemoveFile", 1)
}

func (ts *TestSuite) TestIngestFile_DBWriteFailureAfterStorageWrite() {
	fileID := uuid.NewString()
	userName := "test-ingest-storage-write-failure"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil).Once()
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil).Once()
	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))

	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Once().Return(encryptedContent, nil)
	fileWritten := ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil).Once()
	sizeRead := ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(len(encryptedContent)), nil).Once().NotBefore(fileWritten)

	ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(sizeRead)
	ts.mockDB.On("Rollback").Return(nil).Once().NotBefore(fileWritten)

	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Once().Return(nil).NotBefore(fileWritten)
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil).Once().NotBefore(fileWritten)
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(errors.New("db connection error")).Once().NotBefore(fileWritten)

	ts.mockArchiveWriter.On("RemoveFile", "archive_unit_test_location", fileID).Return(nil).Once().NotBefore(fileWritten)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err, "expected error when ingesting file with db write failure after storage write")
	ts.mockArchiveWriter.AssertNumberOfCalls(ts.T(), "RemoveFile", 1)
}

// A commit error does not prove the transaction was rolled back: Postgres may have committed
// before the reply was lost. The archived object must be kept in that case, otherwise the
// database can end up pointing at an object that no longer exists.
func (ts *TestSuite) TestIngestFile_CommitFailureKeepsArchiveObject() {
	fileID := uuid.NewString()
	userName := "test-ingest-commit-failure"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil).Once()
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil).Once()
	encryptedContent, _ := ts.encryptBytes([]byte("test file content"))

	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Once().Return(encryptedContent, nil)
	ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil).Once()
	ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(1), nil).Once()

	ts.mockDB.On("BeginTransaction").Return(nil).Once()
	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Return(nil).Once()
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil).Once()
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(nil).Once()
	ts.mockDB.On("SetArchived", "archive_unit_test_location", mock.Anything, fileID).Return(nil).Once()
	ts.mockDB.On("UpdateFileEventLog", fileID, "archived", "ingest", mock.Anything, mock.Anything).Return(nil).Once()
	ts.mockDB.On("Commit").Return(errors.New("connection lost while waiting for commit reply")).Once()
	ts.mockDB.On("Rollback").Return(nil).Once()

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err, "expected error when the commit fails")
	ts.mockArchiveWriter.AssertNotCalled(ts.T(), "RemoveFile", mock.Anything, mock.Anything)
	ts.mockBroker.AssertNotCalled(ts.T(), "Publish", mock.Anything, mock.Anything)
}

func (ts *TestSuite) TestIngestFile_BaseCase() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	encryptedContent, encryptedChecksum := ts.encryptBytes([]byte("test file content"))

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil)
	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Return(encryptedContent, nil)
	// No storage I/O may happen inside the transaction: the write and the size lookup
	// must both complete before BeginTransaction.
	fileWritten := ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil)
	sizeRead := ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(1), nil).NotBefore(fileWritten)
	ts.mockDB.On("BeginTransaction").Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("Commit").Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("Rollback").Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("SetArchived", "archive_unit_test_location", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "archived", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error when ingesting file")
	ts.mockArchiveWriter.AssertNumberOfCalls(ts.T(), "WriteFile", 1)
	ts.mockDB.AssertCalled(ts.T(), "SetArchived", "archive_unit_test_location", database.FileInfo{
		Size:             1,
		Path:             fileID,
		UploadedChecksum: fmt.Sprintf("%x", encryptedChecksum),
	}, fileID)
	ts.mockDB.AssertNumberOfCalls(ts.T(), "UpdateFileEventLog", 2)
	ts.mockBroker.AssertNumberOfCalls(ts.T(), "Publish", 1)
}

// A deployment with a project code stores the inbox directory as "<code><delimiter><rawuser>", so
// the anonymized path on the trigger must be resolved against that layout before the inbox read.
// Resolving it as the stock normalized username instead reads from a directory that does not exist
// and the file is never ingested.
func (ts *TestSuite) TestIngestFile_ProjectCode_ResolvesInboxPath() {
	fileID := uuid.NewString()
	// The "@" matters: the stock branch would normalize it to "_", the project-code branch keeps
	// the username raw, so the expected path below differs by more than the prefix.
	userName := "dummy@elixir-europe.org"
	filePath := "files/TestIngestMessage.c4gh"
	ts.useProjectCode()

	encryptedContent, encryptedChecksum := ts.encryptBytes([]byte("test file content"))

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil)
	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", "p11-dummy@elixir-europe.org/files/TestIngestMessage.c4gh").Return(encryptedContent, nil)
	ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil)
	ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(1), nil)
	ts.mockDB.On("BeginTransaction").Return(nil)
	ts.mockDB.On("Commit").Return(nil)
	ts.mockDB.On("Rollback").Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("SetArchived", "archive_unit_test_location", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "archived", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error when ingesting file")
	ts.mockInboxReader.AssertExpectations(ts.T())
	ts.mockDB.AssertCalled(ts.T(), "SetArchived", "archive_unit_test_location", database.FileInfo{
		Size:             1,
		Path:             fileID,
		UploadedChecksum: fmt.Sprintf("%x", encryptedChecksum),
	}, fileID)
}

// Non-s3inbox flow (e.g. FEGA-Norway via TSD): nothing pre-registers the file, so ingest's
// catch-all (status "") is the first registration point. It must register AND archive in one
// pass; an early return after RegisterFile would park the file at "registered" and verify would
// never run. Guards the v3.1.72 catch-all regression.
func (ts *TestSuite) TestIngestFile_NotRegistered_FallsThroughToArchive() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	encryptedContent, encryptedChecksum := ts.encryptBytes([]byte("test file content"))

	ts.mockDB.On("GetFileStatus", fileID).Return("", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockInboxReader.On("FindFile", inboxpath.ResolveInboxPath(filePath, userName)).Return("submission_unit_test_location", nil)
	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Return(encryptedContent, nil)
	// The registration transaction must be committed before the archive write starts, and
	// the archive transaction must not open before the write and size lookup are done.
	registerBegun := ts.mockDB.On("BeginTransaction").Return(nil).Once()
	registered := ts.mockDB.On("RegisterFile", &fileID, "submission_unit_test_location", filePath, userName).Return(fileID, nil).Once().NotBefore(registerBegun)
	uploaded := ts.mockDB.On("UpdateFileEventLog", fileID, "uploaded", "ingest", mock.Anything, mock.Anything).Return(nil).Once().NotBefore(registered)
	registerCommitted := ts.mockDB.On("Commit").Return(nil).Once().NotBefore(uploaded)
	fileWritten := ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil).NotBefore(registerCommitted)
	sizeRead := ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(1), nil).NotBefore(fileWritten)
	ts.mockDB.On("BeginTransaction").Return(nil).Once().NotBefore(sizeRead)
	ts.mockDB.On("Commit").Return(nil).Once().NotBefore(sizeRead)
	ts.mockDB.On("Rollback").Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(nil).NotBefore(sizeRead)
	ts.mockDB.On("SetArchived", "archive_unit_test_location", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "archived", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error ingesting a non-registered file")

	ts.mockInboxReader.AssertNumberOfCalls(ts.T(), "FindFile", 1)
	ts.mockDB.AssertNumberOfCalls(ts.T(), "RegisterFile", 1)
	ts.mockArchiveWriter.AssertNumberOfCalls(ts.T(), "WriteFile", 1)
	ts.mockDB.AssertCalled(ts.T(), "SetArchived", "archive_unit_test_location", database.FileInfo{
		Size:             1,
		Path:             fileID,
		UploadedChecksum: fmt.Sprintf("%x", encryptedChecksum),
	}, fileID)
	ts.mockDB.AssertNumberOfCalls(ts.T(), "UpdateFileEventLog", 3)
	ts.mockBroker.AssertNumberOfCalls(ts.T(), "Publish", 1)
}

// The catch-all crossed with a project code: the combination FEGA-Norway actually runs, since it
// uploads through TSD rather than s3inbox and namespaces every inbox directory by project. The
// path handed to FindFile is the one the file is stored under, so resolving it as the stock
// normalized username leaves the file unfindable and the ingest never starts.
func (ts *TestSuite) TestIngestFile_NotRegistered_ProjectCode_ResolvesInboxPath() {
	fileID := uuid.NewString()
	// The "@" matters: the stock branch would normalize it to "_", the project-code branch keeps
	// the username raw, so the expected path below differs by more than the prefix.
	userName := "dummy@elixir-europe.org"
	filePath := "files/TestIngestMessage.c4gh"
	ts.useProjectCode()

	encryptedContent, encryptedChecksum := ts.encryptBytes([]byte("test file content"))

	ts.mockDB.On("GetFileStatus", fileID).Return("", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockDB.On("BeginTransaction").Return(nil)
	ts.mockDB.On("Commit").Return(nil)
	ts.mockDB.On("Rollback").Return(nil)
	ts.mockInboxReader.On("FindFile", "p11-dummy@elixir-europe.org/files/TestIngestMessage.c4gh").Return("submission_unit_test_location", nil)
	ts.mockDB.On("RegisterFile", &fileID, "submission_unit_test_location", filePath, userName).Return(fileID, nil)
	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", "p11-dummy@elixir-europe.org/files/TestIngestMessage.c4gh").Return(encryptedContent, nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "uploaded", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "submitted", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockDB.On("SetKeyHash", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("StoreHeader", mock.Anything, fileID).Return(nil)
	ts.mockArchiveWriter.On("WriteFile", fileID, mock.Anything).Return("archive_unit_test_location", nil)
	ts.mockArchiveReader.On("GetFileSize", "archive_unit_test_location", fileID).Return(int64(1), nil)
	ts.mockDB.On("SetArchived", "archive_unit_test_location", mock.Anything, fileID).Return(nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "archived", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", mock.Anything, mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error when ingesting file")
	// The anonymized path, not the resolved one, is what gets registered: the mapper resolves it
	// again on cleanup.
	ts.mockDB.AssertCalled(ts.T(), "RegisterFile", &fileID, "submission_unit_test_location", filePath, userName)
	ts.mockInboxReader.AssertExpectations(ts.T())
	ts.mockDB.AssertCalled(ts.T(), "SetArchived", "archive_unit_test_location", database.FileInfo{
		Size:             1,
		Path:             fileID,
		UploadedChecksum: fmt.Sprintf("%x", encryptedChecksum),
	}, fileID)
}

func (ts *TestSuite) TestIngestFile_NotRegistered_NotFoundInInbox() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	ts.mockDB.On("GetFileStatus", fileID).Return("", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockInboxReader.On("FindFile", inboxpath.ResolveInboxPath(filePath, userName)).Return("", storageerrors.ErrorFileNotFoundInLocation)
	ts.mockBroker.On("Publish", "error", mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Equal(ts.T(), nil, err)

	ts.mockBroker.AssertCalled(ts.T(), "Publish", "error", mock.Anything)
}

func (ts *TestSuite) TestIngestFile_NoSubmissionLocation() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockDB.On("UpdateFileEventLog", fileID, "error", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", "error", mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err)

	ts.mockDB.AssertCalled(ts.T(), "UpdateFileEventLog", fileID, "error", "ingest", mock.Anything, mock.Anything)
	ts.mockBroker.AssertCalled(ts.T(), "Publish", "error", mock.Anything)
}

func (ts *TestSuite) TestIngestFile_AlreadyIngested() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	ts.mockDB.On("GetFileStatus", fileID).Return("verified", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockBroker.On("Publish", "error", mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err)
	ts.mockBroker.AssertCalled(ts.T(), "Publish", "error", mock.Anything)
}

func (ts *TestSuite) TestIngestFile_RemovedStatus() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := fmt.Sprintf("/%v/TestIngestMessage.c4gh", userName)

	ts.mockDB.On("GetFileStatus", fileID).Return("removed", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("", nil)
	ts.mockBroker.On("Publish", "error", mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err)
	ts.mockBroker.AssertCalled(ts.T(), "Publish", "error", mock.Anything)
}

func (ts *TestSuite) TestIngestFile_MissingFile() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	ts.mockDB.On("GetFileStatus", fileID).Return("uploaded", nil)
	ts.mockDB.On("GetSubmissionLocation", fileID).Return("submission_unit_test_location", nil)
	ts.mockInboxReader.On("NewFileReader", "submission_unit_test_location", inboxpath.ResolveInboxPath(filePath, userName)).Return(nil, storageerrors.ErrorFileNotFoundInLocation)
	ts.mockDB.On("UpdateFileEventLog", fileID, "error", "ingest", mock.Anything, mock.Anything).Return(nil)
	ts.mockBroker.On("Publish", "error", mock.Anything).Return(nil)

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.NoError(ts.T(), err, "unexpected error ingesting a missing file")

	ts.mockDB.AssertCalled(ts.T(), "UpdateFileEventLog", fileID, "error", "ingest", mock.Anything, mock.Anything)
	ts.mockBroker.AssertCalled(ts.T(), "Publish", "error", mock.Anything)
}

func (ts *TestSuite) TestIngestFile_DatabaseError() {
	fileID := uuid.NewString()
	userName := "test-ingest"
	filePath := "files/TestIngestMessage.c4gh"

	ts.mockDB.On("GetFileStatus", fileID).Return("", errors.New("some error"))

	message := createMessage("ingest", filePath, userName, fileID)
	callbacks, err := ts.ingest.handleMessage(context.Background(), message)
	for _, cb := range callbacks {
		cb()
	}
	assert.Error(ts.T(), err, "expected error when ingest has db issue")
}

func createMessage(triggerType, filePath, userID, messageKey string) *broker.Message {
	body := schema.IngestionTrigger{
		Type:     triggerType,
		FilePath: filePath,
		User:     userID,
	}
	bodyJSON, _ := json.Marshal(body)

	return &broker.Message{Key: messageKey, Body: bodyJSON}
}

func (ts *TestSuite) TestDecryptRecoversFromMalformedHeader() {
	// A header declaring a single packet of length 8 (no payload) made crypt4gh
	// v1.15.0 panic or over-allocate. decrypt must return an error so ingest
	// fails the file to the error queue instead of crashing and crash-looping on
	// the redelivered message.
	// magic + version 1 + packet count 1 + packet{length 8, method 0}.
	malformed, err := hex.DecodeString("6372797074346768" + "01000000" + "01000000" + "08000000" + "00000000")
	ts.Require().NoError(err)

	_, err = ts.ingest.decrypt(io.NopCloser(bytes.NewReader(malformed)))
	ts.ErrorContains(err, "too short")
}

// unknownTypePacket is a header packet whose type is neither data encryption
// parameters (0) nor data edit list (1).
type unknownTypePacket struct{}

func (unknownTypePacket) GetPacketType() headers.HeaderPacketType { return 99 }

func (unknownTypePacket) MarshalBinary() ([]byte, error) {
	// packet type 99 (little endian) followed by a few payload bytes
	return []byte{99, 0, 0, 0, 0, 0, 0, 0}, nil
}

func (ts *TestSuite) TestDecryptRecoversFromUnknownPacketType() {
	// A well-formed header packet encrypted to the archive key whose decrypted
	// packet type is unknown. crypt4gh v1.15.0 left the packet nil and panicked
	// on a nil pointer dereference; v1.15.2 skips it, so the header has no usable
	// key and decrypt must return an error, never a panic.
	_, writerPrivateKey, err := keys.GenerateKeyPair()
	ts.Require().NoError(err)
	var magic [8]byte
	copy(magic[:], headers.MagicNumber)
	header := headers.Header{
		MagicNumber:       magic,
		Version:           1,
		HeaderPacketCount: 1,
		HeaderPackets: []headers.HeaderPacket{{
			WriterPrivateKey:       writerPrivateKey,
			ReaderPublicKey:        ts.publicKey,
			HeaderEncryptionMethod: headers.X25519ChaCha20IETFPoly1305,
			EncryptedHeaderPacket:  unknownTypePacket{},
		}},
	}
	hdr, err := header.MarshalBinary()
	ts.Require().NoError(err)

	_, err = ts.ingest.decrypt(io.NopCloser(bytes.NewReader(hdr)))
	ts.ErrorContains(err, "no valid keys found")
}
