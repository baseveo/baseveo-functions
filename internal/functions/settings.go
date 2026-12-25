// Package functions holds what a function is: its name, its versions and their settings.
package functions

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/baseveo/baseveo-functions/internal/cron"
)

// The access rules of a version.
const (
	// AccessUser needs an API key and a signed-in user.
	AccessUser = "user"
	// AccessKey needs an API key.
	AccessKey = "key"
	// AccessPublic needs nothing.
	AccessPublic = "public"
)

// The contexts of a version.
const (
	// ContextProcess keeps global variables from one call to the next.
	ContextProcess = "process"
	// ContextRequest gives each call a new JavaScript context.
	ContextRequest = "request"
)

const (
	maximumTCP       = 16
	maximumSchedules = 20
	// MaximumAnswerTime bounds a call whose client waits for the answer, whatever the version asks:
	// the gateway waits a little longer.
	MaximumAnswerTime = 150 * time.Second
)

// Settings are what a version says about itself. They never change.
type Settings struct {
	Access  string `json:"access"`
	Context string `json:"context"`
	// TCP are the host:port destinations the function may reach other than with HTTP.
	TCP []string `json:"tcp"`
	// TimeoutSeconds bounds a call, the work it leaves for later included.
	TimeoutSeconds int `json:"timeout_seconds"`
	// CPUMilliseconds is the CPU time of a call.
	CPUMilliseconds int `json:"cpu_milliseconds"`
	MemoryMiB       int `json:"memory_mib"`
	// Processes is how many calls an instance runs at once.
	Processes int        `json:"processes"`
	Schedules []Schedule `json:"schedules"`
}

// Schedule is a call the service makes by itself.
type Schedule struct {
	Cron     string `json:"cron"`
	Timezone string `json:"timezone"`
	// Path is what the function sees after its name.
	Path string `json:"path"`
}

// Maximums are the operator's.
type Maximums struct {
	Timeout   time.Duration
	CPU       time.Duration
	MemoryMiB int
	Processes int
}

// InvalidError is a refused part of an upload.
type InvalidError struct {
	Parameter string
	Message   string
	Expected  []string
}

func (invalid *InvalidError) Error() string { return invalid.Parameter + ": " + invalid.Message }

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// reserved are the first segments that the service keeps for itself.
var reserved = []string{"admin", "executions", "healthz", "readyz"}

// ValidName tells whether name can name a function.
func ValidName(name string) bool {
	return validName.MatchString(name) && !slices.Contains(reserved, name)
}

// Complete gives every setting left out its default, and refuses what is not possible here.
func (settings Settings) Complete(maximums Maximums) (Settings, error) {
	choose := func(parameter string, value *string, expected ...string) error {
		if *value == "" {
			*value = expected[0]
		}
		if !slices.Contains(expected, *value) {
			return &InvalidError{Parameter: parameter, Message: "unknown value", Expected: expected}
		}
		return nil
	}
	bound := func(parameter string, value *int, fallback, minimum, maximum int) error {
		if *value == 0 {
			*value = min(fallback, maximum)
		}
		if *value < minimum || *value > maximum {
			return &InvalidError{Parameter: parameter, Message: fmt.Sprintf("must be between %d and %d here", minimum, maximum)}
		}
		return nil
	}
	for _, err := range []error{
		choose("access", &settings.Access, AccessUser, AccessKey, AccessPublic),
		choose("context", &settings.Context, ContextProcess, ContextRequest),
		bound("timeout_seconds", &settings.TimeoutSeconds, 150, 1, int(maximums.Timeout/time.Second)),
		bound("cpu_milliseconds", &settings.CPUMilliseconds, 2000, 50, int(maximums.CPU/time.Millisecond)),
		// Deno alone needs about 60 MiB.
		bound("memory_mib", &settings.MemoryMiB, 256, 128, maximums.MemoryMiB),
		bound("processes", &settings.Processes, 4, 1, maximums.Processes),
	} {
		if err != nil {
			return Settings{}, err
		}
	}
	if len(settings.TCP) > maximumTCP {
		return Settings{}, &InvalidError{Parameter: "tcp", Message: fmt.Sprintf("at most %d destinations", maximumTCP)}
	}
	hosts := map[string]bool{}
	settings.TCP = append([]string{}, settings.TCP...)
	for _, target := range settings.TCP {
		host, port, err := net.SplitHostPort(target)
		number, portErr := strconv.Atoi(port)
		if err != nil || portErr != nil || number < 1 || number > 65535 || !validHost(host) {
			return Settings{}, &InvalidError{Parameter: "tcp", Message: strconv.Quote(target) + " must be written name:port, such as db.example.com:5432"}
		}
		if hosts[target] {
			return Settings{}, &InvalidError{Parameter: "tcp", Message: target + " is there twice"}
		}
		hosts[target] = true
	}
	if len(settings.Schedules) > maximumSchedules {
		return Settings{}, &InvalidError{Parameter: "schedules", Message: fmt.Sprintf("at most %d schedules", maximumSchedules)}
	}
	settings.Schedules = append([]Schedule{}, settings.Schedules...)
	for index := range settings.Schedules {
		if err := settings.Schedules[index].complete(); err != nil {
			return Settings{}, err
		}
	}
	return settings, nil
}

// CheckSettings refuses a function.json that a deployment would refuse.
func CheckSettings(content []byte, maximums Maximums) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	var settings Settings
	if err := decoder.Decode(&settings); err != nil {
		return fmt.Errorf("not the settings of a function: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("one JSON object is expected, and nothing after it")
	}
	_, err := settings.Complete(maximums)
	return err
}

func (schedule *Schedule) complete() error {
	if schedule.Timezone == "" {
		schedule.Timezone = "UTC"
	}
	if schedule.Path == "" {
		schedule.Path = "/"
	}
	if _, err := cron.Parse(schedule.Cron); err != nil {
		return &InvalidError{Parameter: "schedules", Message: strconv.Quote(schedule.Cron) + ": " + err.Error()}
	}
	// "Local" would be the server's zone, which another server does not share.
	if _, err := time.LoadLocation(schedule.Timezone); err != nil || schedule.Timezone == "Local" {
		return &InvalidError{Parameter: "schedules", Message: strconv.Quote(schedule.Timezone) + " is not a time zone, such as Europe/Paris"}
	}
	if !strings.HasPrefix(schedule.Path, "/") || strings.ContainsAny(schedule.Path, "?#\r\n ") {
		return &InvalidError{Parameter: "schedules", Message: "a path starts with / and has no query"}
	}
	return nil
}

var hostLabels = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// validHost accepts names only: the name goes in the /etc/hosts of the sandbox.
func validHost(host string) bool {
	return len(host) <= 253 && hostLabels.MatchString(host) && net.ParseIP(host) == nil
}

// Timeout is the longest a call may last.
func (settings Settings) Timeout() time.Duration {
	return time.Duration(settings.TimeoutSeconds) * time.Second
}

// CPU is the CPU time a call may use.
func (settings Settings) CPU() time.Duration {
	return time.Duration(settings.CPUMilliseconds) * time.Millisecond
}
