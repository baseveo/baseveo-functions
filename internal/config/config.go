// Package config reads the settings of the service from environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/secret"
	"github.com/baseveo/baseveo-go/gatewayauth"
)

// Config holds the settings.
type Config struct {
	Port string
	// DatabaseURL connects as the owner of the schema baseveo_functions, which owns nothing else.
	DatabaseURL   string
	GatewaySecret string
	// GatewayAddress is the internal host:port of the gateway, the only one a function reaches.
	GatewayAddress string
	AnonKey        string
	Keys           *secret.Keys
	// AllowedHosts, when there are some, are the only names functions reach with HTTP.
	AllowedHosts []string
	// Processes is how many sandboxes run at once, all functions together.
	Processes int
	// Spares is how many sandboxes are started ahead, among Processes.
	Spares    int
	Maximums  functions.Maximums
	Retention time.Duration
}

// Port returns the port the service listens on. It needs no other setting, for the healthcheck
// command.
func Port(lookup func(string) (string, bool)) string { return valueOr(lookup, "PORT", "8006") }

// Database reads what the commands that only use the database need.
func Database(lookup func(string) (string, bool)) (url string, keys *secret.Keys, err error) {
	url = valueOr(lookup, "DATABASE_URL", "")
	if url == "" {
		err = errors.New("DATABASE_URL is required")
	}
	keys, keysErr := secret.ParseKeys(valueOr(lookup, "FUNCTIONS_ENCRYPTION_KEYS", ""))
	if keysErr != nil {
		err = errors.Join(err, fmt.Errorf("FUNCTIONS_ENCRYPTION_KEYS: %w", keysErr))
	}
	return url, keys, err
}

// Load reads the settings through lookup (os.LookupEnv in production) and reports every problem at once.
func Load(lookup func(string) (string, bool)) (Config, error) {
	var problems []error
	collect := func(err error) {
		if err != nil {
			problems = append(problems, err)
		}
	}
	settings := Config{
		Port:           Port(lookup),
		GatewaySecret:  valueOr(lookup, "GATEWAY_SECRET", ""),
		GatewayAddress: valueOr(lookup, "GATEWAY_ADDRESS", "gateway:8000"),
		AnonKey:        valueOr(lookup, "ANON_KEY", ""),
	}
	var err error
	settings.DatabaseURL, settings.Keys, err = Database(lookup)
	collect(err)
	if _, err := gatewayauth.New(settings.GatewaySecret); err != nil {
		collect(fmt.Errorf("GATEWAY_SECRET: %w", err))
	}
	if _, _, err := net.SplitHostPort(settings.GatewayAddress); err != nil {
		collect(errors.New("GATEWAY_ADDRESS must be written host:port"))
	}
	if settings.AnonKey == "" {
		collect(errors.New("ANON_KEY is required: functions get it as BASEVEO_ANON_KEY"))
	}
	for host := range strings.SplitSeq(valueOr(lookup, "FUNCTIONS_ALLOWED_HOSTS", ""), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			if strings.ContainsAny(host, ":/*") {
				collect(fmt.Errorf("FUNCTIONS_ALLOWED_HOSTS: %q must be a name, such as api.example.com, or .example.com for every name below it", host))
			}
			settings.AllowedHosts = append(settings.AllowedHosts, host)
		}
	}
	number := func(name string, fallback, minimum, maximum int) int {
		value, err := strconv.Atoi(valueOr(lookup, name, strconv.Itoa(fallback)))
		if err != nil || value < minimum || value > maximum {
			collect(fmt.Errorf("%s must be a number between %d and %d", name, minimum, maximum))
		}
		return value
	}
	duration := func(name string, fallback, minimum, maximum time.Duration) time.Duration {
		value, err := time.ParseDuration(valueOr(lookup, name, fallback.String()))
		if err != nil || value < minimum || value > maximum {
			collect(fmt.Errorf("%s must be a duration between %s and %s, such as %s", name, minimum, maximum, fallback))
		}
		return value
	}
	settings.Processes = number("FUNCTIONS_PROCESSES", DefaultMaximums.Processes, 1, 1000)
	settings.Spares = number("FUNCTIONS_SPARES", 1, 0, settings.Processes)
	settings.Maximums = functions.Maximums{
		Timeout:   duration("FUNCTIONS_MAX_TIMEOUT", DefaultMaximums.Timeout, time.Second, time.Hour),
		CPU:       duration("FUNCTIONS_MAX_CPU", DefaultMaximums.CPU, 50*time.Millisecond, time.Hour),
		MemoryMiB: number("FUNCTIONS_MAX_MEMORY_MIB", DefaultMaximums.MemoryMiB, 128, 16384),
		Processes: settings.Processes,
	}
	settings.Retention = duration("FUNCTIONS_RETENTION", 7*24*time.Hour, time.Hour, 365*24*time.Hour)
	if len(problems) > 0 {
		return Config{}, errors.Join(problems...)
	}
	return settings, nil
}

// DefaultMaximums are those of a server whose operator changed none.
var DefaultMaximums = functions.Maximums{Timeout: 15 * time.Minute, CPU: 30 * time.Second, MemoryMiB: 512, Processes: 8}

func valueOr(lookup func(string) (string, bool), name, fallback string) string {
	if value, found := lookup(name); found && value != "" {
		return value
	}
	return fallback
}
