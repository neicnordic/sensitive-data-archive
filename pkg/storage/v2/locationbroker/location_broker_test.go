package locationbroker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type mockDatabase struct {
	mock.Mock
}

func (m *mockDatabase) GetObjectCountOfLocation(_ context.Context, backend, location string) (uint64, error) {
	args := m.Called(backend, location)

	return args.Get(0).(uint64), args.Error(1)
}

func (m *mockDatabase) GetSizeAndObjectCountOfLocation(_ context.Context, location string) (uint64, uint64, error) {
	args := m.Called(location)

	return args.Get(0).(uint64), args.Get(1).(uint64), args.Error(2)
}

type LocationBrokerTestSuite struct {
	suite.Suite
}

func TestLocationBrokerTestSuite(t *testing.T) {
	suite.Run(t, new(LocationBrokerTestSuite))
}

func (ts *LocationBrokerTestSuite) TestGetSize() {
	mockDb := &mockDatabase{}
	mockDb.On("GetSizeAndObjectCountOfLocation", "mock_location").Return(uint64(123), uint64(321), nil).Once()

	lb, err := NewLocationBroker(mockDb)
	if err != nil {
		ts.FailNow(err.Error())
	}

	size, err := lb.GetSize(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(123), size)
}

func (ts *LocationBrokerTestSuite) TestGetObjectCount() {
	mockDb := &mockDatabase{}
	mockDb.On("GetObjectCountOfLocation", "inbox", "mock_location").Return(uint64(321), nil).Once()

	lb, err := NewLocationBroker(mockDb)
	if err != nil {
		ts.FailNow(err.Error())
	}

	count, err := lb.GetObjectCount(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(321), count)
}

func (ts *LocationBrokerTestSuite) TestGetObjectCount_WithCache() {
	mockDb := &mockDatabase{}
	mockDb.On("GetObjectCountOfLocation", "inbox", "mock_location").Return(uint64(321), nil).Once()

	lb, err := NewLocationBroker(mockDb, CacheTTL(time.Second*60))
	if err != nil {
		ts.FailNow(err.Error())
	}

	countFromDB, err := lb.GetObjectCount(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(321), countFromDB)

	countFromCache, err := lb.GetObjectCount(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(countFromDB, countFromCache)
	mockDb.AssertNumberOfCalls(ts.T(), "GetObjectCountOfLocation", 1)
}

func (ts *LocationBrokerTestSuite) TestGetSize_WithCache() {
	mockDb := &mockDatabase{}
	mockDb.On("GetSizeAndObjectCountOfLocation", "mock_location").Return(uint64(123), uint64(321), nil).Once()

	lb, err := NewLocationBroker(mockDb, CacheTTL(time.Second*60))
	if err != nil {
		ts.FailNow(err.Error())
	}

	sizeFromDB, err := lb.GetSize(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(123), sizeFromDB)

	sizeFromCache, err := lb.GetSize(context.TODO(), "inbox", "mock_location")
	ts.NoError(err)
	ts.Equal(sizeFromDB, sizeFromCache)
	mockDb.AssertNumberOfCalls(ts.T(), "GetSizeAndObjectCountOfLocation", 1)
}

// TestGetSize_AfterCachedObjectCount checks that a cached count-only lookup is not returned as a size.
func (ts *LocationBrokerTestSuite) TestGetSize_AfterCachedObjectCount() {
	mockDb := &mockDatabase{}
	mockDb.On("GetObjectCountOfLocation", "archive", "mock_location").Return(uint64(5), nil).Once()
	mockDb.On("GetSizeAndObjectCountOfLocation", "mock_location").Return(uint64(123), uint64(5), nil).Once()

	lb, err := NewLocationBroker(mockDb, CacheTTL(time.Second*60))
	if err != nil {
		ts.FailNow(err.Error())
	}

	count, err := lb.GetObjectCount(context.TODO(), "archive", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(5), count)

	size, err := lb.GetSize(context.TODO(), "archive", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(123), size)

	size, err = lb.GetSize(context.TODO(), "archive", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(123), size)
	count, err = lb.GetObjectCount(context.TODO(), "archive", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(5), count)

	mockDb.AssertNumberOfCalls(ts.T(), "GetObjectCountOfLocation", 1)
	mockDb.AssertNumberOfCalls(ts.T(), "GetSizeAndObjectCountOfLocation", 1)
}

func (ts *LocationBrokerTestSuite) TestGetSize_WithDefaultFinderFunc() {
	mockDb := &mockDatabase{}

	lb, err := NewLocationBroker(mockDb)
	if err != nil {
		ts.FailNow(err.Error())
	}
	lb.RegisterSizeAndCountFinderFunc("sync", func(_ string) bool {
		return true
	}, func(_ context.Context, _ string) (uint64, uint64, error) {
		return uint64(789), uint64(987), nil
	})

	size, err := lb.GetSize(context.TODO(), "sync", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(789), size)
}

func (ts *LocationBrokerTestSuite) TestGetObjectCount_WithDefaultFinderFunc() {
	mockDb := &mockDatabase{}

	lb, err := NewLocationBroker(mockDb)
	if err != nil {
		ts.FailNow(err.Error())
	}
	lb.RegisterSizeAndCountFinderFunc("sync", func(_ string) bool {
		return true
	}, func(_ context.Context, _ string) (uint64, uint64, error) {
		return uint64(789), uint64(987), nil
	})

	size, err := lb.GetObjectCount(context.TODO(), "sync", "mock_location")
	ts.NoError(err)
	ts.Equal(uint64(987), size)
}
