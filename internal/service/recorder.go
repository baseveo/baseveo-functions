package service

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
)

const (
	recordInterval = time.Second
	recordBuffer   = 2000
	recordBatch    = 200
	// What an instance writes in the database for requests, so that a function that writes a lot
	// in each of its calls does not fill the disk. The others are always kept whole.
	outputPerSecond = 1 << 20
	outputBurst     = 16 << 20
	// maximumHeld is what these outputs may take in memory while the database does not answer.
	maximumHeld = 32 << 20

	outputNotKept = "[not kept: the functions write too much]"
)

// recorder writes the end of calls in groups, apart from the calls themselves.
type recorder struct {
	store   records
	logger  *slog.Logger
	metrics *Metrics
	// held is the size of the outputs of requests that are not written yet.
	held    atomic.Int64
	calls   chan postgres.Finished
	stop    chan struct{}
	stopped chan struct{}
}

// records keeps the end of calls, all of those it is given or none.
type records interface {
	Record(ctx context.Context, calls []postgres.Finished) error
}

func newRecorder(store records, logger *slog.Logger, metrics *Metrics) *recorder {
	recorder := &recorder{
		store: store, logger: logger, metrics: metrics,
		calls: make(chan postgres.Finished, recordBuffer), stop: make(chan struct{}), stopped: make(chan struct{}),
	}
	go recorder.run()
	return recorder
}

func (recorder *recorder) add(call postgres.Finished) {
	if call.Trigger != functions.TriggerRequest {
		// Its row says that it runs until this is written.
		recorder.calls <- call
		return
	}
	// A request that ended well in silence is only counted.
	if call.Failure == "" && call.Output == "" {
		return
	}
	if recorder.held.Add(size(call)) > maximumHeld {
		recorder.release(call)
		call.Output = outputNotKept
		recorder.metrics.dropped()
	}
	select {
	case recorder.calls <- call:
	default:
		recorder.release(call)
		recorder.metrics.dropped()
	}
}

// size is what the output of a request takes in memory. Every outputNotKept is the same one.
func size(call postgres.Finished) int64 {
	if call.Trigger != functions.TriggerRequest || call.Output == outputNotKept {
		return 0
	}
	return int64(len(call.Output))
}

// release tells that the outputs of calls are no longer held.
func (recorder *recorder) release(calls ...postgres.Finished) {
	for _, call := range calls {
		recorder.held.Add(-size(call))
	}
}

// bound leaves out the newest calls beyond recordBuffer. Requests go first: the row of any other
// call would say that it runs, then that it crashed.
func (recorder *recorder) bound(waiting []postgres.Finished) []postgres.Finished {
	leaveOut := func(index int) {
		recorder.release(waiting[index])
		recorder.metrics.dropped()
		waiting = slices.Delete(waiting, index, index+1)
	}
	for index := len(waiting) - 1; index >= 0 && len(waiting) > recordBuffer; index-- {
		if waiting[index].Trigger == functions.TriggerRequest {
			leaveOut(index)
		}
	}
	for len(waiting) > recordBuffer {
		leaveOut(len(waiting) - 1)
	}
	return waiting
}

func (recorder *recorder) run() {
	defer close(recorder.stopped)
	ticker := time.NewTicker(recordInterval)
	defer ticker.Stop()
	allowance := outputBurst
	var waiting []postgres.Finished
	write := func(ctx context.Context) {
		if len(waiting) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := recorder.store.Record(ctx, waiting); err != nil {
			recorder.logger.Error("calls not recorded, tried again", "count", len(waiting), "error", err)
			waiting = recorder.bound(waiting)
			return
		}
		recorder.release(waiting...)
		waiting = waiting[:0:0]
	}
	for {
		select {
		case call := <-recorder.calls:
			if call.Trigger == functions.TriggerRequest {
				if len(call.Output) > allowance {
					recorder.release(call)
					call.Output = outputNotKept
					recorder.metrics.dropped()
				}
				allowance -= len(call.Output)
			}
			if waiting = append(waiting, call); len(waiting) == recordBatch {
				write(context.Background())
			}
		case <-ticker.C:
			allowance = min(outputBurst, allowance+outputPerSecond)
			write(context.Background())
		case <-recorder.stop:
			for {
				select {
				case call := <-recorder.calls:
					waiting = append(waiting, call)
					continue
				default:
				}
				write(context.Background())
				return
			}
		}
	}
}

// close writes what is left. No call may end after it.
func (recorder *recorder) close(ctx context.Context) {
	close(recorder.stop)
	select {
	case <-recorder.stopped:
	case <-ctx.Done():
	}
}
