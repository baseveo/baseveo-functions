package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
)

// database refuses every record while it is away.
type database struct {
	mutex sync.Mutex
	away  bool
	kept  map[string]postgres.Finished
}

func (database *database) Record(_ context.Context, calls []postgres.Finished) error {
	database.mutex.Lock()
	defer database.mutex.Unlock()
	if database.away {
		return errors.New("the database is away")
	}
	for _, call := range calls {
		database.kept[call.ID] = call
	}
	return nil
}

func (database *database) comesBack() {
	database.mutex.Lock()
	defer database.mutex.Unlock()
	database.away = false
}

func (metrics *Metrics) lost() int64 {
	metrics.mutex.Lock()
	defer metrics.mutex.Unlock()
	return metrics.notRecorded
}

func TestWithoutDatabaseRequestsDoNotWaitAndMemoryIsBounded(t *testing.T) {
	store, metrics := &database{away: true, kept: map[string]postgres.Finished{}}, newMetrics()
	recorder := newRecorder(store, slog.New(slog.DiscardHandler), metrics)
	output := strings.Repeat("x", 256<<10)
	const requests = 3 * recordBuffer

	begun := time.Now()
	for index := range requests {
		recorder.add(postgres.Finished{ID: fmt.Sprint("request-", index), Trigger: functions.TriggerRequest, Failure: "function_error", Output: output})
		require.LessOrEqual(t, recorder.held.Load(), int64(maximumHeld))
	}
	assert.Less(t, time.Since(begun), 2*time.Second, "requests waited for the database")
	recorder.add(postgres.Finished{ID: "background", Trigger: functions.TriggerAsync, Output: "done"})
	time.Sleep(recordInterval + recordInterval/2) // At least one refused writing.
	store.comesBack()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	recorder.close(ctx)
	require.NoError(t, ctx.Err())

	assert.Equal(t, "done", store.kept["background"].Output, "the row of this call would say that it crashed")
	assert.Zero(t, recorder.held.Load(), "outputs that were written still count")
	assert.GreaterOrEqual(t, metrics.lost(), int64(requests-len(store.kept)), "calls were left out in silence")
}

func TestRequestsAreLeftOutBeforeOtherCalls(t *testing.T) {
	metrics := newMetrics()
	recorder := &recorder{metrics: metrics}
	var waiting []postgres.Finished
	for index := range recordBuffer {
		waiting = append(waiting, postgres.Finished{ID: fmt.Sprint(index), Trigger: functions.TriggerRequest})
	}
	waiting = append(waiting, postgres.Finished{ID: "schedule", Trigger: functions.TriggerSchedule}, postgres.Finished{ID: "event", Trigger: functions.TriggerEvent})

	kept := recorder.bound(waiting)

	require.Len(t, kept, recordBuffer)
	assert.Equal(t, []string{"0", "schedule", "event"}, []string{kept[0].ID, kept[recordBuffer-2].ID, kept[recordBuffer-1].ID})
	assert.Equal(t, int64(2), metrics.lost(), "a call left out must be counted")
}
