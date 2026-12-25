package service

import (
	"context"
	"log/slog"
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
)

// recorder writes the end of calls in groups, apart from the calls themselves.
type recorder struct {
	store   *postgres.Store
	logger  *slog.Logger
	metrics *Metrics
	calls   chan postgres.Finished
	stop    chan struct{}
	stopped chan struct{}
}

func newRecorder(store *postgres.Store, logger *slog.Logger, metrics *Metrics) *recorder {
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
	select {
	case recorder.calls <- call:
	default:
		recorder.metrics.dropped()
	}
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
			// Bounded: the newest are lost first, while the database does not answer.
			waiting = waiting[:min(len(waiting), recordBuffer)]
			return
		}
		waiting = waiting[:0:0]
	}
	for {
		select {
		case call := <-recorder.calls:
			if call.Trigger == functions.TriggerRequest {
				if len(call.Output) > allowance {
					call.Output = "[not kept: the functions write too much]"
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
