package service

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
)

func written(t *testing.T, metrics *Metrics, processes sandbox.Counts) string {
	t.Helper()
	var text strings.Builder
	require.NoError(t, metrics.Write(&text, processes))
	return text.String()
}

func TestMetricsSayWhyACallIsSlow(t *testing.T) {
	metrics := newMetrics()
	metrics.called(postgres.Finished{
		Function: "hello", Trigger: functions.TriggerRequest, Cold: true,
		Waited: 200 * time.Millisecond, Duration: 3 * time.Second, CPU: 500 * time.Millisecond,
	})
	metrics.called(postgres.Finished{Function: "hello", Trigger: functions.TriggerRequest, Duration: time.Millisecond})

	text := written(t, metrics, sandbox.Counts{Live: 3, Busy: 2, Maximum: 8, Memory: 1 << 20})

	for _, line := range []string{
		`calls_total{function="hello",trigger="request",result="ok"} 2`,
		`call_wait_seconds_bucket{function="hello",le="0.1"} 1`,
		`call_wait_seconds_bucket{function="hello",le="0.25"} 2`,
		`call_duration_seconds_bucket{function="hello",le="2.5"} 1`,
		`call_duration_seconds_bucket{function="hello",le="+Inf"} 2`,
		`call_duration_seconds_count{function="hello"} 2`,
		`cold_starts_total{function="hello"} 1`,
		`cpu_seconds_total{function="hello"} 0.5`,
		`processes_busy 2`,
		`processes_maximum 8`,
		`processes_memory_bytes 1048576`,
	} {
		assert.Contains(t, text, "\nbaseveo_functions_"+line+"\n")
	}
}

func TestAClientThatLeavesIsNoOutage(t *testing.T) {
	assert.Equal(t, "client_left", refusal(context.Canceled))
	assert.Equal(t, "function_busy", refusal(sandbox.ErrBusy))
	assert.Equal(t, "function_busy", refusal(functions.ErrFull))
	assert.Equal(t, "functions_unavailable", refusal(fmt.Errorf("load: %w", sandbox.ErrUnavailable)))
}

func TestFailedDeploymentsAreCountedByReason(t *testing.T) {
	metrics := newMetrics()
	// Shown before the first failure, or an alert on an increase would miss it.
	assert.Contains(t, written(t, metrics, sandbox.Counts{}), `deployments_failed_total{reason="function_does_not_start"} 0`)

	metrics.deployed(nil)
	metrics.deployed(sandbox.NewStartError("SyntaxError"))
	metrics.deployed(&functions.InvalidError{Parameter: "bundle"})
	metrics.deployed(functions.ErrConflict)
	metrics.deployed(fmt.Errorf("read secrets: %w", sandbox.ErrUnavailable))
	metrics.deployed(context.Canceled)

	text := written(t, metrics, sandbox.Counts{})
	assert.Contains(t, text, "\nbaseveo_functions_deployments_total 1\n")
	for _, reason := range deploymentReasons {
		assert.Contains(t, text, fmt.Sprintf("deployments_failed_total{reason=%q} 1\n", reason))
	}
}

func TestADeletedFunctionLeavesTheMetrics(t *testing.T) {
	metrics := newMetrics()
	metrics.refused("kept", functions.TriggerRequest, reasonBusy)
	metrics.refused("deleted", functions.TriggerRequest, reasonBusy)

	metrics.keep(map[string]functions.Function{"kept": {}})

	text := written(t, metrics, sandbox.Counts{})
	assert.Contains(t, text, `function="kept"`)
	assert.NotContains(t, text, "deleted")
}

func TestAReaderOfMetricsThatStopsReadingHoldsNoCall(t *testing.T) {
	metrics := newMetrics()
	reader, writer := io.Pipe()
	go func() { _ = metrics.Write(writer, sandbox.Counts{}) }()
	_, err := reader.Read(make([]byte, 1)) // It reads one byte, then nothing.
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })

	counted := make(chan struct{})
	go func() {
		metrics.called(postgres.Finished{Function: "hello", Trigger: functions.TriggerRequest})
		close(counted)
	}()

	select {
	case <-counted:
	case <-time.After(5 * time.Second):
		t.Fatal("a call waits for the reader of the metrics")
	}
}

func TestAnOutageOfTheDatabaseShowsInTheMetrics(t *testing.T) {
	version := 1
	known := map[string]functions.Function{"hello": {Name: "hello", Enabled: true, ActiveVersion: &version}, "disabled": {Name: "disabled"}}
	service := &Service{Metrics: newMetrics()}
	service.Metrics.keep(known)
	// Shown before the first failure, or an alert on an increase would miss it.
	text := written(t, service.Metrics, sandbox.Counts{})
	assert.Contains(t, text, `calls_total{function="hello",trigger="request",result="functions_unavailable"} 0`)
	assert.NotContains(t, text, "disabled")

	service.known.Store(&snapshot{byName: known, at: time.Now().Add(-2 * maximumStaleness)})
	for _, name := range []string{"hello", "a-name-that-a-caller-chose"} {
		_, err := service.Find(name)
		require.ErrorIs(t, err, sandbox.ErrUnavailable)
	}

	text = written(t, service.Metrics, sandbox.Counts{})
	assert.Contains(t, text, `calls_total{function="hello",trigger="request",result="functions_unavailable"} 1`)
	assert.NotContains(t, text, "a-name-that-a-caller-chose")
}
