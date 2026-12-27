package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
)

// Metrics count what this instance did, in the text format of Prometheus. Their labels only take
// values that the service chooses and the names of functions that exist, so that no caller can
// make them grow.
type Metrics struct {
	mutex       sync.Mutex
	functions   map[string]*functionMetrics
	failed      map[string]int64
	deployments int64
	notRecorded int64
	refusals    int64
}

// functionMetrics are those of one function.
type functionMetrics struct {
	calls     map[outcome]int64
	durations histogram
	waits     histogram
	cold      int64
	cpu       time.Duration
}

type outcome struct{ trigger, result string }

// buckets are upper bounds, in seconds.
var buckets = [...]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 150}

type histogram struct {
	counts [len(buckets) + 1]int64
	sum    float64
}

func (histogram *histogram) observe(value time.Duration) {
	position, _ := slices.BinarySearch(buckets[:], value.Seconds())
	histogram.counts[position]++
	histogram.sum += value.Seconds()
}

// Why a call did not start, or an upload did not become active.
const (
	reasonBusy        = "function_busy"
	reasonUnavailable = "functions_unavailable"
	reasonInvalid     = "invalid_function"
	reasonNotStarting = "function_does_not_start"
	reasonConflict    = "version_conflict"
)

// These are all shown from the start: an alert sees the first failure only if there was a zero
// before.
var (
	requestResults = []string{"ok", sandbox.FailureError, sandbox.FailureCrashed, sandbox.FailureTimeout, reasonBusy, reasonUnavailable}

	deploymentReasons = []string{sandbox.FailureCancelled, reasonNotStarting, reasonUnavailable, reasonInvalid, reasonConflict}
)

func newMetrics() *Metrics {
	return &Metrics{functions: map[string]*functionMetrics{}, failed: map[string]int64{}}
}

// of gives the metrics of a function. The caller holds the lock.
func (metrics *Metrics) of(function string) *functionMetrics {
	one := metrics.functions[function]
	if one == nil {
		one = &functionMetrics{calls: map[outcome]int64{}}
		for _, result := range requestResults {
			one.calls[outcome{functions.TriggerRequest, result}] = 0
		}
		metrics.functions[function] = one
	}
	return one
}

func (metrics *Metrics) called(call postgres.Finished) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	result := call.Failure
	if result == "" {
		result = "ok"
	}
	one := metrics.of(call.Function)
	one.calls[outcome{call.Trigger, result}]++
	one.durations.observe(call.Duration)
	one.waits.observe(call.Waited)
	one.cpu += call.CPU
	if call.Cold {
		one.cold++
	}
}

// refused counts a call that did not start.
func (metrics *Metrics) refused(function, trigger, reason string) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	metrics.of(function).calls[outcome{trigger, reason}]++
}

// refusal says why a call did not start.
func refusal(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return sandbox.FailureCancelled
	case errors.Is(err, sandbox.ErrBusy), errors.Is(err, functions.ErrFull):
		return reasonBusy
	default:
		return reasonUnavailable
	}
}

// deployed counts an upload, by what became of it.
func (metrics *Metrics) deployed(err error) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	if err == nil {
		metrics.deployments++
		return
	}
	reason := reasonUnavailable
	if _, invalid := errors.AsType[*functions.InvalidError](err); invalid {
		reason = reasonInvalid
	} else if _, stopped := errors.AsType[*sandbox.StartError](err); stopped {
		reason = reasonNotStarting
	} else if errors.Is(err, functions.ErrConflict) {
		reason = reasonConflict
	} else if errors.Is(err, context.Canceled) {
		reason = sandbox.FailureCancelled
	}
	metrics.failed[reason]++
}

// keep shows every function that runs, and forgets those that were deleted.
func (metrics *Metrics) keep(known map[string]functions.Function) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	maps.DeleteFunc(metrics.functions, func(name string, _ *functionMetrics) bool {
		_, found := known[name]
		return !found
	})
	for name, function := range known {
		if function.Runs() {
			metrics.of(name)
		}
	}
}

func (metrics *Metrics) dropped() { metrics.count(&metrics.notRecorded) }

// ConnectionRefused counts a destination that functions may not reach.
func (metrics *Metrics) ConnectionRefused() { metrics.count(&metrics.refusals) }

func (metrics *Metrics) count(value *int64) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	*value++
}

// Write gives the metrics, those of the processes included.
func (metrics *Metrics) Write(writer io.Writer, processes sandbox.Counts) error {
	// Sent after the lock is released: a slow reader must not hold the calls.
	_, err := io.WriteString(writer, metrics.text(processes))
	return err
}

func (metrics *Metrics) text(processes sandbox.Counts) string {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	var text strings.Builder
	header := func(name, kind, help string) {
		fmt.Fprintf(&text, "# HELP baseveo_functions_%s %s\n# TYPE baseveo_functions_%s %s\n", name, help, name, kind)
	}
	names := slices.Sorted(maps.Keys(metrics.functions))

	header("calls_total", "counter", "Calls, by function, trigger and result.")
	for _, name := range names {
		calls := metrics.functions[name].calls
		for _, one := range slices.SortedFunc(maps.Keys(calls), func(a, b outcome) int {
			return strings.Compare(a.trigger+" "+a.result, b.trigger+" "+b.result)
		}) {
			fmt.Fprintf(&text, "baseveo_functions_calls_total{function=%q,trigger=%q,result=%q} %d\n", name, one.trigger, one.result, calls[one])
		}
	}
	histograms := func(metric, help string, of func(*functionMetrics) *histogram) {
		header(metric, "histogram", help)
		for _, name := range names {
			one := of(metrics.functions[name])
			var total int64
			for index, count := range one.counts {
				total += count
				bound := "+Inf"
				if index < len(buckets) {
					bound = fmt.Sprint(buckets[index])
				}
				fmt.Fprintf(&text, "baseveo_functions_%s_bucket{function=%q,le=%q} %d\n", metric, name, bound, total)
			}
			fmt.Fprintf(&text, "baseveo_functions_%s_sum{function=%q} %g\n", metric, name, one.sum)
			fmt.Fprintf(&text, "baseveo_functions_%s_count{function=%q} %d\n", metric, name, total)
		}
	}
	histograms("call_duration_seconds", "Duration of calls that started, the work after the answer included.",
		func(one *functionMetrics) *histogram { return &one.durations })
	histograms("call_wait_seconds", "Time that calls that started waited for a process, its start included.",
		func(one *functionMetrics) *histogram { return &one.waits })
	header("cold_starts_total", "counter", "Calls that started a process, by function.")
	for _, name := range names {
		fmt.Fprintf(&text, "baseveo_functions_cold_starts_total{function=%q} %d\n", name, metrics.functions[name].cold)
	}
	header("cpu_seconds_total", "counter", "CPU time of calls, by function.")
	for _, name := range names {
		fmt.Fprintf(&text, "baseveo_functions_cpu_seconds_total{function=%q} %g\n", name, metrics.functions[name].cpu.Seconds())
	}
	header("deployments_failed_total", "counter", "Uploads that did not become active, by reason.")
	for _, reason := range deploymentReasons {
		fmt.Fprintf(&text, "baseveo_functions_deployments_failed_total{reason=%q} %d\n", reason, metrics.failed[reason])
	}
	for _, one := range []struct {
		name, kind, help string
		value            int64
	}{
		{"processes", "gauge", "Sandboxes that run.", int64(processes.Live)},
		{"processes_busy", "gauge", "Sandboxes that serve a call.", int64(processes.Busy)},
		{"processes_spare", "gauge", "Sandboxes started ahead, for no function yet.", int64(processes.Spare)},
		{"processes_maximum", "gauge", "Sandboxes that may run at once.", int64(processes.Maximum)},
		{"processes_memory_bytes", "gauge", "Memory that sandboxes use now.", processes.Memory},
		{"waiting_calls", "gauge", "Calls that wait for a process.", int64(processes.Waiting)},
		{"processes_started_total", "counter", "Sandboxes started.", int64(processes.Started)},
		{"spares_used_total", "counter", "Sandboxes started ahead that a function got.", int64(processes.Adopted)},
		{"processes_failed_total", "counter", "Sandboxes that did not start.", int64(processes.Failed)},
		{"processes_stopped_total", "counter", "Sandboxes stopped, whatever the reason.", int64(processes.Discarded)},
		{"refused_connections_total", "counter", "Connections of functions to a destination they may not reach.", metrics.refusals},
		{"deployments_total", "counter", "Versions made active by an upload.", metrics.deployments},
		{"calls_not_recorded_total", "counter", "Calls whose record or output was left out.", metrics.notRecorded},
	} {
		header(one.name, one.kind, one.help)
		fmt.Fprintf(&text, "baseveo_functions_%s %d\n", one.name, one.value)
	}
	return text.String()
}
