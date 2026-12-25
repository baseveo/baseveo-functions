package service

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
)

// Metrics count what this instance did, in the text format of Prometheus.
type Metrics struct {
	mutex       sync.Mutex
	calls       map[string]int64
	seconds     map[string]float64
	durations   map[string][]int64
	deployments int64
	notRecorded int64
	refusals    int64
}

// buckets are upper bounds, in seconds.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 150}

func newMetrics() *Metrics {
	return &Metrics{calls: map[string]int64{}, seconds: map[string]float64{}, durations: map[string][]int64{}}
}

func (metrics *Metrics) called(call postgres.Finished) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	result := call.Failure
	if result == "" {
		result = "ok"
	}
	metrics.calls[fmt.Sprintf(`function=%q,trigger=%q,result=%q`, call.Function, call.Trigger, result)]++
	name := fmt.Sprintf(`function=%q`, call.Function)
	seconds := call.Duration.Seconds()
	metrics.seconds[name] += seconds
	if metrics.durations[name] == nil {
		metrics.durations[name] = make([]int64, len(buckets)+1)
	}
	position, _ := slices.BinarySearch(buckets, seconds)
	metrics.durations[name][position]++
}

// refused counts a call that did not start.
func (metrics *Metrics) refused(function string, err error) {
	result := "functions_unavailable"
	if errors.Is(err, sandbox.ErrBusy) {
		result = "function_busy"
	}
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	metrics.calls[fmt.Sprintf(`function=%q,trigger="request",result=%q`, function, result)]++
}

func (metrics *Metrics) deployed() { metrics.count(&metrics.deployments) }
func (metrics *Metrics) dropped()  { metrics.count(&metrics.notRecorded) }

// ConnectionRefused counts a destination that functions may not reach.
func (metrics *Metrics) ConnectionRefused() { metrics.count(&metrics.refusals) }

func (metrics *Metrics) count(value *int64) {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	*value++
}

// Write gives the metrics, those of the processes included.
func (metrics *Metrics) Write(writer io.Writer, processes sandbox.Counts) error {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	var text strings.Builder
	header := func(name, kind, help string) {
		fmt.Fprintf(&text, "# HELP baseveo_functions_%s %s\n# TYPE baseveo_functions_%s %s\n", name, help, name, kind)
	}
	header("calls_total", "counter", "Calls, by function, trigger and result.")
	for _, labels := range slices.Sorted(maps.Keys(metrics.calls)) {
		fmt.Fprintf(&text, "baseveo_functions_calls_total{%s} %d\n", labels, metrics.calls[labels])
	}
	header("call_duration_seconds", "histogram", "Duration of calls that started, the work after the answer included.")
	for _, labels := range slices.Sorted(maps.Keys(metrics.durations)) {
		var total int64
		for index, count := range metrics.durations[labels] {
			total += count
			bound := "+Inf"
			if index < len(buckets) {
				bound = fmt.Sprint(buckets[index])
			}
			fmt.Fprintf(&text, "baseveo_functions_call_duration_seconds_bucket{%s,le=%q} %d\n", labels, bound, total)
		}
		fmt.Fprintf(&text, "baseveo_functions_call_duration_seconds_sum{%s} %g\n", labels, metrics.seconds[labels])
		fmt.Fprintf(&text, "baseveo_functions_call_duration_seconds_count{%s} %d\n", labels, total)
	}
	for _, one := range []struct {
		name, kind, help string
		value            int64
	}{
		{"processes", "gauge", "Sandboxes that run.", int64(processes.Live)},
		{"waiting_calls", "gauge", "Calls that wait for a process.", int64(processes.Waiting)},
		{"processes_started_total", "counter", "Sandboxes started.", int64(processes.Started)},
		{"processes_failed_total", "counter", "Sandboxes that did not start.", int64(processes.Failed)},
		{"processes_stopped_total", "counter", "Sandboxes stopped, whatever the reason.", int64(processes.Discarded)},
		{"refused_connections_total", "counter", "Connections of functions to a destination they may not reach.", metrics.refusals},
		{"deployments_total", "counter", "Versions made active by an upload.", metrics.deployments},
		{"calls_not_recorded_total", "counter", "Calls whose record or output was left out.", metrics.notRecorded},
	} {
		header(one.name, one.kind, one.help)
		fmt.Fprintf(&text, "baseveo_functions_%s %d\n", one.name, one.value)
	}
	_, err := io.WriteString(writer, text.String())
	return err
}
