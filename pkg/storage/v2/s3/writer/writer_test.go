package writer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

	s3Mock1, s3Mock2   *mockS3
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

type mockS3 struct {
	server  *httptest.Server
	buckets map[string]map[string]string // "bucket name" -> "file name" -> "content"
}

func (m *mockS3) handler(w http.ResponseWriter, req *http.Request) {
	switch {
	case strings.HasSuffix(req.RequestURI, "PutObject"):
		m.PutObject(w, req)
	case strings.HasSuffix(req.RequestURI, "ListBuckets"):
		m.ListBuckets(w)
	case req.Method == "PUT":
		m.CreateBucket(w, req)
	case req.Method == "DELETE":
		m.Delete(w, req)
	case strings.HasSuffix(req.RequestURI, "list-type=2"):
		m.ListFiles(w, req)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}
func (m *mockS3) ListFiles(w http.ResponseWriter, req *http.Request) {
	bucket := strings.Split(strings.Split(req.RequestURI, "/")[1], "?")[0]

	var b strings.Builder
	_, _ = b.WriteString(`
<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
   <IsTruncated>false</IsTruncated>`)

	for buk, files := range m.buckets {
		if buk != bucket {
			continue
		}

		for fileName, fileContent := range files {
			_, _ = b.WriteString(`
      <Contents>
         <Size>` + strconv.Itoa(len(fileContent)) + `</Size>
         <Key>` + fileName + `</Key>
      </Contents>`)
		}
	}

	_, _ = b.WriteString(`
   </ListBucketResult>
`)
	_, _ = w.Write([]byte(b.String()))
}
func (m *mockS3) ListBuckets(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)

	var b strings.Builder
	_, _ = b.WriteString(`
<?xml version="1.0" encoding="UTF-8"?>
<ListAllMyBucketsResult>
   <Buckets>`)

	for bucket := range m.buckets {
		_, _ = b.WriteString(`
      <Bucket>
         <BucketArn>` + bucket + `</BucketArn>
         <BucketRegion>us-east-1</BucketRegion>
         <Name>` + bucket + `</Name>
      </Bucket>`)
	}
	_, _ = b.WriteString(`
   </Buckets>
   <Owner>
      <DisplayName>mock</DisplayName>
      <ID>mock</ID>
   </Owner>
</ListAllMyBucketsResult>
`)
	_, _ = w.Write([]byte(b.String()))
}
func (m *mockS3) Delete(w http.ResponseWriter, req *http.Request) {
	bucket := strings.Split(req.RequestURI, "/")[1]
	fileName := strings.Split(strings.Split(req.RequestURI, "/")[2], "?")[0]

	delete(m.buckets[bucket], fileName)
	w.WriteHeader(http.StatusOK)
}
func (m *mockS3) PutObject(w http.ResponseWriter, req *http.Request) {
	bucket := strings.Split(req.RequestURI, "/")[1]

	if _, ok := m.buckets[bucket]; !ok {
		w.WriteHeader(http.StatusNotFound)

		return
	}

	content, err := io.ReadAll(req.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)

		return
	}

	fileName := strings.Split(strings.Split(req.RequestURI, "/")[2], "?")[0]

	m.buckets[bucket][fileName] = string(content)
}

func (m *mockS3) CreateBucket(w http.ResponseWriter, req *http.Request) {
	bucket := strings.TrimPrefix(req.RequestURI, "/")

	if _, ok := m.buckets[bucket]; ok {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	m.buckets[bucket] = make(map[string]string)
	w.WriteHeader(http.StatusOK)
}

func TestReaderTestSuite(t *testing.T) {
	suite.Run(t, new(WriterTestSuite))
}

func (ts *WriterTestSuite) SetupSuite() {
	ts.configDir = ts.T().TempDir()

	ts.s3Mock1 = &mockS3{}
	ts.s3Mock1.buckets = map[string]map[string]string{}
	ts.s3Mock1.server = httptest.NewServer(http.HandlerFunc(ts.s3Mock1.handler))
	ts.s3Mock2 = &mockS3{}
	ts.s3Mock2.buckets = map[string]map[string]string{}
	ts.s3Mock2.server = httptest.NewServer(http.HandlerFunc(ts.s3Mock2.handler))

	err := os.WriteFile(filepath.Join(ts.configDir, "config.yaml"), []byte(fmt.Sprintf(`
storage:
  test:
    s3:
    - endpoint: %s
      access_key: access_key1
      secret_key: secret_key1
      disable_https: true
      region: us-east-1
      max_objects: 10
      max_size: 10kb
      max_buckets: 3
      bucket_prefix: bucket_in_1-
    - endpoint: %s
      access_key: access_key2
      secret_key: secret_key2
      disable_https: true
      region: us-east-1
      max_objects: 5
      max_size: 5kb
      max_buckets: 3
      bucket_prefix: bucket_in_2-
`, ts.s3Mock1.server.URL, ts.s3Mock2.server.URL)), 0600)
	if err != nil {
		ts.FailNow(err.Error())
	}

	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.SetConfigType("yaml")
	viper.SetConfigFile(filepath.Join(ts.configDir, "config.yaml"))

	if err := viper.ReadInConfig(); err != nil {
		ts.FailNow(err.Error())
	}
}

func (ts *WriterTestSuite) SetupTest() {
	ts.s3Mock1.buckets = map[string]map[string]string{}
	ts.s3Mock2.buckets = map[string]map[string]string{}
	ts.locationBrokerMock = &mockLocationBroker{}

	var err error
	ts.locationBrokerMock.On("RegisterSizeAndCountFinderFunc").Return().Once()
	ts.writer, err = NewWriter(context.TODO(), "test", ts.locationBrokerMock)
	if err != nil {
		ts.FailNow(err.Error())
	}
}

func (ts *WriterTestSuite) TestWriteFile_AllEmpty() {
	content := "test file 1"

	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(0, nil).Once()

	contentReader := bytes.NewReader([]byte(content))
	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL))
	ts.Equal(ts.s3Mock1.buckets["bucket_in_1-1"]["test_file_1.txt"], content)
	ts.Equal(fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL), location)
}
func (ts *WriterTestSuite) TestWriteFile_FirstFullSecondBucketExists() {
	content := "test file 1"

	ts.s3Mock1.buckets["bucket_in_1-2"] = make(map[string]string)
	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(11, nil).Once()
	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL)).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL)).Return(0, nil).Once()

	contentReader := bytes.NewReader([]byte(content))
	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL))
	ts.Equal(ts.s3Mock1.buckets["bucket_in_1-2"]["test_file_1.txt"], content)
	ts.Equal(fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL), location)
}

func (ts *WriterTestSuite) TestWriteFile_FirstEndpoint_FirstBucketFull() {
	content := "test file 1"

	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(11, nil).Once()

	contentReader := bytes.NewReader([]byte(content))
	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.Equal(ts.s3Mock1.buckets["bucket_in_1-2"]["test_file_1.txt"], content)
	ts.Equal(fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL), location)
}

func (ts *WriterTestSuite) TestWriteFile_FirstEndpointFull() {
	content := "test file 2"

	ts.s3Mock1.buckets = map[string]map[string]string{"bucket_in_1-1": make(map[string]string), "bucket_in_1-2": make(map[string]string), "bucket_in_1-3": make(map[string]string)}
	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(11, nil).Once()
	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL)).Return(11, nil).Once()
	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-3", ts.s3Mock1.server.URL)).Return(11, nil).Once()

	ts.locationBrokerMock.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_2-1", ts.s3Mock2.server.URL)).Return(0, nil).Once()
	ts.locationBrokerMock.On("GetSize", fmt.Sprintf("%s/bucket_in_2-1", ts.s3Mock2.server.URL)).Return(0, nil).Once()

	contentReader := bytes.NewReader([]byte(content))
	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_1-3", ts.s3Mock1.server.URL))

	ts.locationBrokerMock.AssertCalled(ts.T(), "GetObjectCount", fmt.Sprintf("%s/bucket_in_2-1", ts.s3Mock2.server.URL))
	ts.locationBrokerMock.AssertCalled(ts.T(), "GetSize", fmt.Sprintf("%s/bucket_in_2-1", ts.s3Mock2.server.URL))
	ts.Equal(ts.s3Mock2.buckets["bucket_in_2-1"]["test_file_1.txt"], content)
	ts.Equal(fmt.Sprintf("%s/bucket_in_2-1", ts.s3Mock2.server.URL), location)
}

func (ts *WriterTestSuite) TestRemoveFile() {
	ts.s3Mock1.buckets["bucket_in_1-1"]["file_to_be_removed"] = "file to be removed content"

	err := ts.writer.RemoveFile(context.TODO(), fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL), "file_to_be_removed")
	ts.NoError(err)

	_, ok := ts.s3Mock1.buckets["bucket_in_1-1"]["file_to_be_removed"]
	ts.False(ok, "file to be removed still exists")
}

func (ts *WriterTestSuite) TestRemoveFile_InvalidLocation() {
	err := ts.writer.RemoveFile(context.TODO(), "http://different_s3_url/bucket", "file_to_be_removed")
	ts.EqualError(err, storageerrors.ErrorNoEndpointConfiguredForLocation.Error())
}

func (ts *WriterTestSuite) TestWriteFile_NoMockLocationBroker_FirstBucketFull() {
	content := "test file 2"
	lb, err := locationbroker.NewLocationBroker(noopLocationDatabase{}, locationbroker.CacheTTL(0))
	ts.NoError(err)

	ts.s3Mock1.buckets["bucket_in_1-1"] = map[string]string{
		"test_file_1.txt":  content,
		"test_file_2.txt":  content,
		"test_file_3.txt":  content,
		"test_file_4.txt":  content,
		"test_file_5.txt":  content,
		"test_file_6.txt":  content,
		"test_file_7.txt":  content,
		"test_file_8.txt":  content,
		"test_file_9.txt":  content,
		"test_file_10.txt": content,
	}

	writer, err := NewWriter(context.TODO(), "test", lb)
	if err != nil {
		ts.FailNow(err.Error())
	}

	contentReader := bytes.NewReader([]byte(content))
	location, err := writer.WriteFile(context.TODO(), "test_file_1.txt", contentReader)
	if err != nil {
		ts.FailNow(err.Error())
	}

	ts.Equal(ts.s3Mock1.buckets["bucket_in_1-2"]["test_file_1.txt"], content)
	ts.Equal(fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL), location)
}

// fillAllEndpoints fills every configured endpoint to its limits: it puts
// max_buckets (3) prefixed buckets on both mock endpoints and makes the
// broker report each of them at more than max_objects (10 and 5), so
// findActiveBucket returns ErrorNoFreeBucket for both endpoints. The
// expectations are deliberately not `.Once()` — the same locations are
// looked up both while constructing the writer and while writing.
func (ts *WriterTestSuite) fillAllEndpoints(broker *mockLocationBroker) {
	ts.s3Mock1.buckets = map[string]map[string]string{}
	ts.s3Mock2.buckets = map[string]map[string]string{}

	for i := 1; i <= 3; i++ {
		bucket1 := fmt.Sprintf("bucket_in_1-%d", i)
		bucket2 := fmt.Sprintf("bucket_in_2-%d", i)
		ts.s3Mock1.buckets[bucket1] = make(map[string]string)
		ts.s3Mock2.buckets[bucket2] = make(map[string]string)
		broker.On("GetObjectCount", fmt.Sprintf("%s/%s", ts.s3Mock1.server.URL, bucket1)).Return(11, nil)
		broker.On("GetObjectCount", fmt.Sprintf("%s/%s", ts.s3Mock2.server.URL, bucket2)).Return(11, nil)
	}
}

// TestNewWriter_AllEndpointsFull_KeepsWriterUsable covers the first half of
// #2546. When every endpoint reports ErrorNoFreeBucket the endpoints are
// still appended to configuredEndpoints so WriteFile can roll over to them
// once space frees up, but activeEndpoint was only assigned on the success
// path. The `len(configuredEndpoints) == 0` guard then passed and NewWriter
// returned a writer with a nil activeEndpoint, which the next WriteFile
// dereferenced. NewWriter must keep the writer usable — a full backend is a
// temporary condition and must not stop the service from starting — while
// leaving activeEndpoint set so nothing dereferences nil.
func (ts *WriterTestSuite) TestNewWriter_AllEndpointsFull_KeepsWriterUsable() {
	broker := &mockLocationBroker{}
	broker.On("RegisterSizeAndCountFinderFunc").Return().Once()
	ts.fillAllEndpoints(broker)

	writer, err := NewWriter(context.TODO(), "test", broker)
	ts.NoError(err, "a full backend is temporary and must not stop the service from starting")
	ts.Require().NotNil(writer)

	ts.NotNil(writer.activeEndpoint, "activeEndpoint must be set even when every endpoint is full, WriteFile dereferences it")
	ts.Len(writer.configuredEndpoints, 2, "full endpoints must stay configured so WriteFile can roll over once space frees up")
}

// TestWriteFile_AllEndpointsFull_FromStart is the write-time consequence of
// the nil activeEndpoint above: the writer is built while every endpoint is
// already full, and the first write panicked in getS3Client. It must return
// ErrorNoFreeBucket instead.
func (ts *WriterTestSuite) TestWriteFile_AllEndpointsFull_FromStart() {
	broker := &mockLocationBroker{}
	broker.On("RegisterSizeAndCountFinderFunc").Return().Once()
	ts.fillAllEndpoints(broker)

	writer, err := NewWriter(context.TODO(), "test", broker)
	ts.Require().NoError(err)

	var location string
	ts.Require().NotPanics(func() {
		location, err = writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte("test file 1")))
	})

	ts.ErrorIs(err, storageerrors.ErrorNoFreeBucket)
	ts.Empty(location)
}

// TestWriteFile_AllEndpointsBecomeFull covers the second half of #2546: the
// writer started with a free bucket, but by the time it writes every
// endpoint is full. The rollover loop `continue`s past each endpoint on
// ErrorNoFreeBucket and ends with activeBucket still empty, and nothing
// checked it, so the upload ran with Bucket: aws.String("").
func (ts *WriterTestSuite) TestWriteFile_AllEndpointsBecomeFull() {
	ts.Require().NotNil(ts.writer.activeEndpoint, "writer starts out with an active endpoint")
	ts.fillAllEndpoints(ts.locationBrokerMock)

	location, err := ts.writer.WriteFile(context.TODO(), "test_file_1.txt", bytes.NewReader([]byte("test file 1")))

	ts.ErrorIs(err, storageerrors.ErrorNoFreeBucket)
	ts.Empty(location)
	ts.NotContains(ts.s3Mock1.buckets, "", "nothing may be uploaded to an empty bucket name")
	ts.NotContains(ts.s3Mock2.buckets, "", "nothing may be uploaded to an empty bucket name")
}

// TestFindActiveBucket_NoLimits checks that an endpoint without max_objects and max_size never asks the
// location broker, whose database lookup can take minutes on a large sda.files (#2695).
func (ts *WriterTestSuite) TestFindActiveBucket_NoLimits() {
	endpoint := &endpointConfig{
		AccessKey:    "access_key1",
		SecretKey:    "secret_key1",
		Region:       "us-east-1",
		Endpoint:     ts.s3Mock1.server.URL,
		DisableHTTPS: true,
		BucketPrefix: "bucket_in_1-",
	}
	broker := &mockLocationBroker{}
	// NewWriter in SetupTest already created bucket_in_1-1
	ts.s3Mock1.buckets = map[string]map[string]string{}

	bucket, err := endpoint.findActiveBucket(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.Equal("bucket_in_1-1", bucket, "the first bucket is created when none exists")
	ts.Contains(ts.s3Mock1.buckets, "bucket_in_1-1")

	ts.s3Mock1.buckets["bucket_in_1-2"] = map[string]string{}
	bucket, err = endpoint.findActiveBucket(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.Equal("bucket_in_1-1", bucket)

	broker.AssertNotCalled(ts.T(), "GetObjectCount", mock.Anything)
	broker.AssertNotCalled(ts.T(), "GetSize", mock.Anything)
}

// TestFindActiveBucket_OnlyMaxObjects checks that the size is not looked up when max_size is not set.
func (ts *WriterTestSuite) TestFindActiveBucket_OnlyMaxObjects() {
	endpoint := &endpointConfig{
		AccessKey:    "access_key1",
		SecretKey:    "secret_key1",
		Region:       "us-east-1",
		Endpoint:     ts.s3Mock1.server.URL,
		DisableHTTPS: true,
		BucketPrefix: "bucket_in_1-",
		MaxObjects:   10,
	}
	ts.s3Mock1.buckets["bucket_in_1-1"] = map[string]string{}
	ts.s3Mock1.buckets["bucket_in_1-2"] = map[string]string{}
	broker := &mockLocationBroker{}
	broker.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(10, nil).Once()
	broker.On("GetObjectCount", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL)).Return(9, nil).Once()

	bucket, err := endpoint.findActiveBucket(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.Equal("bucket_in_1-2", bucket)
	broker.AssertExpectations(ts.T())
	broker.AssertNotCalled(ts.T(), "GetSize", mock.Anything)
}

// TestFindActiveBucket_OnlyMaxSize checks that the object count is not looked up when max_objects is not set.
func (ts *WriterTestSuite) TestFindActiveBucket_OnlyMaxSize() {
	endpoint := &endpointConfig{
		AccessKey:    "access_key1",
		SecretKey:    "secret_key1",
		Region:       "us-east-1",
		Endpoint:     ts.s3Mock1.server.URL,
		DisableHTTPS: true,
		BucketPrefix: "bucket_in_1-",
		maxSizeBytes: 100,
	}
	ts.s3Mock1.buckets["bucket_in_1-1"] = map[string]string{}
	ts.s3Mock1.buckets["bucket_in_1-2"] = map[string]string{}
	broker := &mockLocationBroker{}
	broker.On("GetSize", fmt.Sprintf("%s/bucket_in_1-1", ts.s3Mock1.server.URL)).Return(100, nil).Once()
	broker.On("GetSize", fmt.Sprintf("%s/bucket_in_1-2", ts.s3Mock1.server.URL)).Return(99, nil).Once()

	bucket, err := endpoint.findActiveBucket(context.TODO(), "test", broker)
	ts.NoError(err)
	ts.Equal("bucket_in_1-2", bucket)
	broker.AssertExpectations(ts.T())
	broker.AssertNotCalled(ts.T(), "GetObjectCount", mock.Anything)
}
