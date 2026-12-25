package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDistributionRoundsUp(t *testing.T) {
	durations := make([]time.Duration, 0, 200)
	for index := 200; index > 0; index-- {
		durations = append(durations, time.Duration(index)*time.Millisecond+time.Nanosecond)
	}

	got := distributionOf(durations)

	assert.Equal(t, distribution{Count: 200, P50: 100_001, P95: 190_001, P99: 198_001, Max: 200_001}, got)
	assert.Equal(t, distribution{}, distributionOf(nil))
}

func TestABudgetIsMissedWhenItIsExceededOrNotMeasured(t *testing.T) {
	for name, budget := range budgets {
		metrics := map[string]int64{}
		for metric, limit := range budget.limits {
			metrics[metric] = limit
		}
		for metric, minimum := range budget.minimums {
			metrics[metric] = minimum
		}
		assert.Empty(t, budget.missed(metrics), name)

		metrics["cold_p99_us"]++
		metrics["concurrent"]--
		delete(metrics, "recovery_ms")
		assert.Len(t, budget.missed(metrics), 3, name)
	}
}
