package main

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
)

// budget is what one machine must reach. The names are those of the release policy, `LIMITS` and
// `MINIMUMS` in scripts/qualification.py of Baseveo/.github.
type budget struct {
	limits, minimums map[string]int64
}

var budgets = map[string]budget{
	"reference": {
		limits: with(map[string]int64{
			"warm_p50_us": 5_000, "warm_p95_us": 15_000, "warm_p99_us": 30_000,
			"auth_p50_us": 10_000, "auth_p95_us": 25_000, "auth_p99_us": 50_000,
			"cold_p50_us": 100_000, "cold_p95_us": 300_000, "cold_p99_us": 500_000,
			"cold_quiet_p50_us": 100_000, "cold_quiet_p95_us": 300_000, "cold_quiet_p99_us": 500_000,
			"cold_alone_p50_us": 400_000, "cold_alone_p95_us": 600_000, "cold_alone_p99_us": 900_000,
		}),
		minimums: map[string]int64{"successful_rps": 500, "seconds": 3600, "concurrent": 100},
	},
	"small": {
		limits: with(map[string]int64{
			"warm_p50_us": 8_000, "warm_p95_us": 25_000, "warm_p99_us": 50_000,
			"auth_p50_us": 15_000, "auth_p95_us": 40_000, "auth_p99_us": 80_000,
			"cold_p50_us": 200_000, "cold_p95_us": 500_000, "cold_p99_us": 900_000,
			"cold_quiet_p50_us": 200_000, "cold_quiet_p95_us": 500_000, "cold_quiet_p99_us": 900_000,
			"cold_alone_p50_us": 800_000, "cold_alone_p95_us": 1_000_000, "cold_alone_p99_us": 1_600_000,
		}),
		minimums: map[string]int64{"successful_rps": 150, "seconds": 3600, "concurrent": 100},
	},
}

// with adds the limits that do not depend on the machine.
func with(latencies map[string]int64) map[string]int64 {
	maps.Copy(latencies, map[string]int64{
		"recovery_ms": 5_000, "propagation_ms": 5_000, "rollback_ms": 10_000, "internal_errors_ppm": 999,
	})
	return latencies
}

// missed lists the budgets that the metrics do not reach. A metric that is absent is missed.
func (budget budget) missed(metrics map[string]int64) []string {
	var missed []string
	for _, name := range slices.Sorted(maps.Keys(budget.limits)) {
		if value, measured := metrics[name]; !measured {
			missed = append(missed, name+" was not measured")
		} else if value > budget.limits[name] {
			missed = append(missed, fmt.Sprintf("%s is %d, more than %d", name, value, budget.limits[name]))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(budget.minimums)) {
		if value, measured := metrics[name]; !measured {
			missed = append(missed, name+" was not measured")
		} else if value < budget.minimums[name] {
			missed = append(missed, fmt.Sprintf("%s is %d, less than %d", name, value, budget.minimums[name]))
		}
	}
	return missed
}

// distribution sums up the durations of one kind of call, in microseconds.
type distribution struct {
	Count int   `json:"count"`
	P50   int64 `json:"p50_us"`
	P95   int64 `json:"p95_us"`
	P99   int64 `json:"p99_us"`
	Max   int64 `json:"max_us"`
}

func distributionOf(durations []time.Duration) distribution {
	if len(durations) == 0 {
		return distribution{}
	}
	sorted := slices.Sorted(slices.Values(durations))
	// The nearest rank, rounded up: a result never looks better than it is.
	at := func(share float64) int64 {
		rank := max(1, int(math.Ceil(share*float64(len(sorted)))))
		return int64(math.Ceil(float64(sorted[rank-1]) / float64(time.Microsecond)))
	}
	return distribution{Count: len(sorted), P50: at(.5), P95: at(.95), P99: at(.99), Max: at(1)}
}

func (distribution distribution) keep(name string, result *report) {
	result.Samples[name] = distribution
	result.Metrics[name+"_p50_us"], result.Metrics[name+"_p95_us"], result.Metrics[name+"_p99_us"] = distribution.P50, distribution.P95, distribution.P99
	fmt.Printf("  %s: p50 %.1f ms, p95 %.1f ms, p99 %.1f ms (%d calls)\n", name,
		float64(distribution.P50)/1000, float64(distribution.P95)/1000, float64(distribution.P99)/1000, distribution.Count)
}
