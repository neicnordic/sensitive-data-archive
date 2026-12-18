package writer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neicnordic/sensitive-data-archive/v4/pkg/storage/v2/locationbroker"
	"github.com/neicnordic/sensitive-data-archive/v4/pkg/storage/v2/storageerrors"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type WriterTestSuite struct {
	suite.Suite
	writer *Writer

	configDir string

	dir1, dir2         string
	locationBrokerMock *mockLocationBroker
}

type mockLocationBroker struct {
	mock.Mock
}

type noopLocationDatabase struct{}

func (noopLocationDatabase) GetObjectCountOfLocation(context.Context, string, string) (uint64, error) {
	return 0, nil
}

func (noopLocationDatabase) GetSizeAndObjectCountOfLocation(context.Context, string) (uint64, uint64, error) {
	return 0, 0, nil
}

func (m *mockLocationBroker) GetObjectCount(_ context.Context, _, location string) (uint64, error) {
	args := m.Called(location)
	count := args.Int(0)
	if count < 0 {
		count = 0
	}
	//nolint:gosec // disable G115
	return uint64(count), args.Error(1)
}

func (m *mockLocationBroker) GetSize(_ context.Context, _, location string) (uint64, error) {
	args := m.Called(location)
	size := args.Int(0)
	if size < 0 {
		size = 0
	}
	//nolint:gosec // disable G115
	return uint64(size), args.Error(1)
}
func (m *mockLocationBroker) RegisterSizeAndCountFinderFunc(_ string, _ func(string) bool, _ func(context.Context, string) (uint64, uint64, error)) {
	_ = m.Called()
}

func TestWriterTestSuite(t *testing.T) {
	suite.Run(t, new(WriterTestSuite))
}

func (ts *WriterTestSuite) SetupTest() {
	ts.configDir = ts.T().TempDir()
	ts.dir1 = ts.T().TempDir()
	ts.dir2 = ts.T().TempDir()
	ts.locationBrokerMock = &mockLocationBroker{}

	err := os.WriteFile(filepath.Join(ts.configDir, "config.yaml"), []byte(fmt.Sprintf(`
storage:
  test:
    posix:
    - path: %s
      max_objects: 10
      max_size: 10kb
    - path: %s
      max_objects: 5
      max_size: 5kb
`, ts.dir1, ts.dir2)), 0600)
	if err != nil {
		ts.FailNow(err.Error())
	}

	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.SetConfigType("yaml")
	viper.SetConfigFile(filepath.Join(ts.configDir, "config.yaml"))

	if err := viper.ReadInConfig(); err != nil {
		ts.FailNow(err.Error())
	}
	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetObjectCount", ts.dir2).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir2).Return(0, nil).Once()
	ts.locationBrokerMock.On("RegisterSizeAndCountFinderFunc").Return().Once()
	ts.writer, err = NewWriter(context.TODO(), "test", ts.locationBrokerMock)
	if err != nil {
		ts.FailNow(err.Error())
	}
}

func (ts *WriterTestSuite) TestWriteFile() {
	content := "test file 1"

	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Once()

	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte(content)))
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir1)
	readContent, err := os.ReadFile(filepath.Join(ts.dir1, "test_file_1.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	ts.Equal(ts.dir1, location)
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir1, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
}
func (ts *WriterTestSuite) TestWriteFile_FaultyContentReader() {
	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Once()

	reader, writer := io.Pipe()
	go func() {
		_, _ = writer.Write([]byte("partial file content"))
		_ = writer.CloseWithError(errors.New("mock error"))
	}()

	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", reader)
	ts.ErrorContains(err, "mock error")
	ts.ErrorContains(err, "failed to write to file")
	ts.Equal("", location)

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir1)
	_, err = os.Stat(filepath.Join(ts.dir1, "test_file_1.txt"))
	ts.ErrorIs(err, fs.ErrNotExist)
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir1, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)

	_ = reader.Close()
}
func (ts *WriterTestSuite) TestWriteFile_FileExist_FaultyContentReader() {
	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Twice()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Twice()

	content := "test file 1 not be overwritten by writeFile with err"
	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte(content)))
	if err != nil {
		ts.FailNow(err.Error())
	}
	ts.Equal(ts.dir1, location)

	reader, writer := io.Pipe()
	go func() {
		_, _ = writer.Write([]byte("partial file content"))
		_ = writer.CloseWithError(errors.New("mock error"))
	}()

	location, err = ts.writer.WriteFile(context.TODO(), "test_file_1.txt", reader)
	ts.ErrorContains(err, "mock error")
	ts.ErrorContains(err, "failed to write to file")
	ts.Equal("", location)

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir1)

	readContent, err := os.ReadFile(filepath.Join(ts.dir1, "test_file_1.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir1, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
	_ = reader.Close()
}
func (ts *WriterTestSuite) TestWriteFile_OverWriteFile() {
	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Twice()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Twice()

	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte("test file 1 to be overwritten")))
	if err != nil {
		ts.FailNow(err.Error())
	}
	ts.Equal(ts.dir1, location)

	content := "new file content"
	location, err = ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte(content)))
	ts.NoError(err)
	ts.Equal(ts.dir1, location)

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir1)

	readContent, err := os.ReadFile(filepath.Join(ts.dir1, "test_file_1.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir1, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
}

func (ts *WriterTestSuite) TestWriteFile_InSubDirectory() {
	content := "test file 1 in sub directory"

	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Once()

	location, err := ts.writer.WriteFile(context.TODO(), "subdir1/subdi2/test_file_1.txt", bytes.NewReader([]byte(content)))
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir2)
	readContent, err := os.ReadFile(filepath.Join(ts.dir1, "subdir1/subdi2/test_file_1.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	ts.Equal(ts.dir1, location)
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir1, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
}
func (ts *WriterTestSuite) TestWriteFile_FirstDirFull() {
	content := "test file 2"

	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(11, nil).Once()
	ts.locationBrokerMock.On("GetObjectCount", ts.dir2).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir2).Return(0, nil).Once()

	location, err := ts.writer.WriteFile(context.TODO(), "test_file_2.txt", bytes.NewReader([]byte(content)))
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir1)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", ts.dir2)
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", ts.dir2)
	readContent, err := os.ReadFile(filepath.Join(ts.dir2, "test_file_2.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	ts.Equal(ts.dir2, location)
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir2, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
}

func (ts *WriterTestSuite) TestRemoveFile() {
	content := "test file 1"

	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Once()

	if _, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte(content))); err != nil {
		ts.FailNow(err.Error())
	}

	ts.NoError(ts.writer.RemoveFile(context.TODO(), ts.dir1, "test_file_1.txt"))
	_, err := os.Stat(filepath.Join(ts.dir1, "test_file_1.txt"))
	ts.ErrorIs(err, fs.ErrNotExist)
}

func (ts *WriterTestSuite) TestRemoveFile_InSubDirectory() {
	content := "test file"

	ts.locationBrokerMock.On("GetObjectCount", ts.dir1).Return(0, nil).Twice()
	ts.locationBrokerMock.On("GetSize", ts.dir1).Return(0, nil).Twice()

	// Create two test files in different directories
	rootParentDir := "dir1"
	dirInRootParent1 := "subdir2"
	dirInRootParent2 := "subdir3"
	file1 := filepath.Join(rootParentDir, dirInRootParent1, "test_file.txt")
	file2 := filepath.Join(rootParentDir, dirInRootParent2, "test_file.txt")

	if _, err := ts.writer.WriteFile(context.TODO(), file1, bytes.NewReader([]byte(content))); err != nil {
		ts.FailNow(err.Error())
	}
	if _, err := ts.writer.WriteFile(context.TODO(), file2, bytes.NewReader([]byte(content))); err != nil {
		ts.FailNow(err.Error())
	}

	// Delete one file
	ts.NoError(ts.writer.RemoveFile(context.TODO(), ts.dir1, file1))
	_, err := os.Stat(filepath.Join(ts.dir1, file1))
	ts.ErrorIs(err, fs.ErrNotExist)

	// Check that the parent directory "dubdir2" is deleted, but subdir1 remains
	_, err = os.Stat(filepath.Join(ts.dir1, filepath.Join(rootParentDir, dirInRootParent1)))
	ts.ErrorIs(err, fs.ErrNotExist)
	_, err = os.Stat(filepath.Join(ts.dir1, rootParentDir))
	ts.NoError(err)

	// Delete one other file
	ts.NoError(ts.writer.RemoveFile(context.TODO(), ts.dir1, file2))
	_, err = os.Stat(filepath.Join(ts.dir1, file2))
	ts.ErrorIs(err, fs.ErrNotExist)

	// Check that all sub directories are now deleted since no files remain within
	_, err = os.Stat(filepath.Join(ts.dir1, filepath.Join(rootParentDir, dirInRootParent2)))
	ts.ErrorIs(err, fs.ErrNotExist)
	_, err = os.Stat(filepath.Join(ts.dir1, rootParentDir))
	ts.ErrorIs(err, fs.ErrNotExist)
}
func (ts *WriterTestSuite) TestRemoveFile_LocationNotConfigured() {
	err := ts.writer.RemoveFile(context.TODO(), "/tmp/no_access_here", "test_file_1.txt")
	ts.EqualError(err, storageerrors.ErrorNoEndpointConfiguredForLocation.Error())
}

func (ts *WriterTestSuite) TestWriteFile_NoMockLocationBroker_FirstDirFull() {
	content := "test file 2"
	lb, err := locationbroker.NewLocationBroker(noopLocationDatabase{}, locationbroker.CacheTTL(0))
	ts.NoError(err)

	writer, err := NewWriter(context.TODO(), "test", lb)
	if err != nil {
		ts.FailNow(err.Error())
	}

	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(ts.dir1, fmt.Sprintf("file-%d.txt", i)), []byte(fmt.Sprintf("file content %d", i)), 0600); err != nil {
			ts.FailNow(err.Error())
		}
	}

	contentReader := bytes.NewReader([]byte(content))
	location, err := writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	readContent, err := os.ReadFile(filepath.Join(ts.dir2, "test_file_1.txt"))
	ts.NoError(err)
	ts.Equal(content, string(readContent))
	ts.Equal(ts.dir2, location)
	// Ensure location/tmp folder empty
	tmpFiles, err := os.ReadDir(filepath.Join(ts.dir2, "tmp"))
	ts.NoError(err)
	ts.Len(tmpFiles, 0)
}

// TestIsUsable_NoLimits checks that a path without max_objects and max_size never asks the
// location broker, whose database lookup can take minutes on a large sda.files (#2695).
func (ts *WriterTestSuite) TestIsUsable_NoLimits() {
	broker := &mockLocationBroker{}

	usable, err := (&endpointConfig{Path: ts.dir1}).isUsable(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.True(usable)
	broker.AssertNotCalled(ts.T(), "GetObjectCount", mock.Anything)
	broker.AssertNotCalled(ts.T(), "GetSize", mock.Anything)
}

// TestIsUsable_OnlyMaxObjects checks that the size is not looked up when max_size is not set.
func (ts *WriterTestSuite) TestIsUsable_OnlyMaxObjects() {
	broker := &mockLocationBroker{}
	broker.On("GetObjectCount", ts.dir1).Return(9, nil).Once()

	usable, err := (&endpointConfig{Path: ts.dir1, MaxObjects: 10}).isUsable(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.True(usable)
	broker.AssertExpectations(ts.T())
	broker.AssertNotCalled(ts.T(), "GetSize", mock.Anything)
}

// TestIsUsable_OnlyMaxSize checks that the object count is not looked up when max_objects is not set.
func (ts *WriterTestSuite) TestIsUsable_OnlyMaxSize() {
	broker := &mockLocationBroker{}
	broker.On("GetSize", ts.dir1).Return(100, nil).Once()

	usable, err := (&endpointConfig{Path: ts.dir1, maxSizeBytes: 100}).isUsable(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.False(usable)
	broker.AssertExpectations(ts.T())
	broker.AssertNotCalled(ts.T(), "GetObjectCount", mock.Anything)
}
