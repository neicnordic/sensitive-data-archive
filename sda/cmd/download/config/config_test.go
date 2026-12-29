package config

import (
	"os"
	"sync"
	"testing"

	configv2 "github.com/neicnordic/sensitive-data-archive/internal/config/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// configv2.Load registers flags on a global FlagSet, so it may only run once
// per test binary (e.g. with -count=2).
var loadConfigOnce sync.Once

func TestAuditRequiredDefaultsToTrue(t *testing.T) {
	loadConfigOnce.Do(func() {
		// Only the required flags are set, so audit.required keeps its default.
		t.Setenv("DB_HOST", "localhost")
		t.Setenv("DB_USER", "test")
		t.Setenv("DB_PASSWORD", "test")
		t.Setenv("GRPC_HOST", "localhost")
		t.Setenv("SERVICE_ORG_NAME", "Test")
		t.Setenv("SERVICE_ORG_URL", "https://test.example.com")
		t.Setenv("JWT_ALLOWED_AUDIENCES", "test")

		oldArgs := os.Args
		os.Args = []string{oldArgs[0]}
		defer func() { os.Args = oldArgs }()

		require.NoError(t, configv2.Load())
	})

	assert.True(t, AuditRequired())
}
