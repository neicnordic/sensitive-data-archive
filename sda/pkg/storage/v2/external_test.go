package storage_test

import (
	"context"
	"io"
	"strings"
	"testing"

	storage "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/locationbroker"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

type locationDatabase struct {
	calls int
}

func (db *locationDatabase) GetObjectCountOfLocation(_ context.Context, _, _ string) (uint64, error) {
	db.calls++

	return 0, nil
}

func (*locationDatabase) GetSizeAndObjectCountOfLocation(_ context.Context, _ string) (uint64, uint64, error) {
	return 0, 0, nil
}

func TestExternalPosixReadWrite(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	path := t.TempDir()
	viper.Set("storage.archive.posix", []map[string]any{{"path": path, "max_objects": 2}})

	ctx := context.Background()
	db := &locationDatabase{}
	locations, err := locationbroker.NewLocationBroker(db, locationbroker.CacheTTL(0))
	require.NoError(t, err)

	writer, err := storage.NewWriter(ctx, "archive", locations)
	require.NoError(t, err)
	location, err := writer.WriteFile(ctx, "example.txt", strings.NewReader("external storage"))
	require.NoError(t, err)
	require.Equal(t, path, location)
	require.Positive(t, db.calls)

	reader, err := storage.NewReader(ctx, "archive")
	require.NoError(t, err)
	file, err := reader.NewFileReader(ctx, location, "example.txt")
	require.NoError(t, err)
	content, err := io.ReadAll(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.Equal(t, "external storage", string(content))
}
