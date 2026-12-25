package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func complete() map[string]string {
	return map[string]string{
		"DATABASE_URL": "postgres://db", "GATEWAY_SECRET": strings.Repeat("s", 32), "ANON_KEY": "anon",
		"FUNCTIONS_ENCRYPTION_KEYS": "one:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))),
	}
}

func lookup(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, found := values[name]
		return value, found
	}
}

func TestLoadsWithWhatHasNoDefault(t *testing.T) {
	settings, err := Load(lookup(complete()))
	require.NoError(t, err)
	assert.Equal(t, "8006", settings.Port)
	assert.Equal(t, "gateway:8000", settings.GatewayAddress)
	assert.Equal(t, 8, settings.Processes)
	assert.Empty(t, settings.AllowedHosts)
}

func TestReportsEveryProblemAtOnceAndNoSecret(t *testing.T) {
	_, err := Load(lookup(map[string]string{"FUNCTIONS_ENCRYPTION_KEYS": "one:my-secret", "FUNCTIONS_PROCESSES": "0", "FUNCTIONS_ALLOWED_HOSTS": "https://a.example.com", "FUNCTIONS_MAX_CPU": "1"}))
	require.Error(t, err)
	for _, name := range []string{"DATABASE_URL", "GATEWAY_SECRET", "ANON_KEY", "FUNCTIONS_ENCRYPTION_KEYS", "FUNCTIONS_PROCESSES", "FUNCTIONS_ALLOWED_HOSTS", "FUNCTIONS_MAX_CPU"} {
		require.ErrorContains(t, err, name)
	}
	assert.NotContains(t, err.Error(), "my-secret")
}
