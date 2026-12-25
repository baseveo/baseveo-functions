package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/baseveo/baseveo-functions/internal/cron"
	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-functions/internal/secret"
)

const (
	dispatchInterval = time.Second
	scheduleInterval = 5 * time.Second
	// leaseMargin covers the start of a process and the writing of the result.
	leaseMargin = 2 * time.Minute
	// putBackDelay is how long a call that found no place waits before it is tried again.
	putBackDelay = 2 * time.Second
)

// Invoke runs a call whose client waits. An error means that it did not start.
func (service *Service) Invoke(ctx context.Context, function functions.Function, call sandbox.Call, answer sandbox.Answer) error {
	call.Facts.Trigger, call.Facts.Version = functions.TriggerRequest, *function.ActiveVersion
	call.Timeout = functions.MaximumAnswerTime
	begun := time.Now()
	record := func(result sandbox.Result) {
		service.finished(function, postgres.Finished{ID: secret.NewID(), Trigger: call.Facts.Trigger, StartedAt: begun}, call.Facts, result)
	}
	err := service.runner.Invoke(ctx, target(function), call, answer, record)
	if start, stopped := errors.AsType[*sandbox.StartError](err); stopped {
		record(sandbox.Result{Failure: sandbox.FailureCrashed, Cold: true, Duration: time.Since(begun), Output: start.Output})
	} else if err != nil {
		service.refused(function, functions.TriggerRequest, call.Facts.RequestID, begun, err)
	}
	return err
}

// refused tells the operator of a call that did not start. It names no error: a function may have
// written it.
func (service *Service) refused(function functions.Function, trigger, requestID string, begun time.Time, err error) {
	reason := refusal(err)
	service.logger.Warn("function not called", "function", function.Name, "version", *function.ActiveVersion, "trigger", trigger,
		"request_id", requestID, "reason", reason, "waited", time.Since(begun).Round(time.Microsecond))
	service.Metrics.refused(function.Name, trigger, reason)
}

func (service *Service) finished(function functions.Function, finished postgres.Finished, facts sandbox.Facts, result sandbox.Result) {
	finished.Function, finished.Version, finished.RequestID = function.Name, *function.ActiveVersion, facts.RequestID
	if facts.User != nil {
		finished.UserID = facts.User.ID
	}
	finished.Failure, finished.Status, finished.Cold = result.Failure, result.Status, result.Cold
	finished.Waited, finished.Duration, finished.CPU, finished.Memory = result.Waited, result.Duration, result.CPU, result.Memory
	finished.Output = result.Output
	service.logger.Info("function called", "function", function.Name, "version", finished.Version, "trigger", finished.Trigger,
		"request_id", finished.RequestID, "status", finished.Status, "failure", finished.Failure, "cold", finished.Cold,
		"waited", finished.Waited.Round(time.Microsecond), "duration", finished.Duration.Round(time.Microsecond),
		"cpu", finished.CPU.Round(time.Microsecond), "memory_bytes", finished.Memory, "output_bytes", len(finished.Output))
	service.Metrics.called(finished)
	service.recorder.add(finished)
}

// kept is an asynchronous call as the database keeps it, encrypted.
type kept struct {
	Method string        `json:"method"`
	Path   string        `json:"path"`
	Query  string        `json:"query"`
	Header http.Header   `json:"header"`
	Body   []byte        `json:"body"`
	Facts  sandbox.Facts `json:"facts"`
	Depth  int           `json:"depth"`
}

// Enqueue keeps a call to run it later, once, and returns its identifier.
func (service *Service) Enqueue(ctx context.Context, function functions.Function, call sandbox.Call, body []byte, runAt time.Time) (string, error) {
	id := secret.NewID()
	content, err := json.Marshal(kept{call.Method, call.Path, call.RawQuery, call.Header, body, call.Facts, call.Depth})
	if err != nil {
		return "", err
	}
	keyID, sealed := service.keys.Seal(content, "execution", id)
	queued := postgres.Queued{ID: id, Function: function.Name, RunAt: runAt, KeyID: &keyID, Sealed: sealed}
	if call.Facts.RequestID != "" {
		queued.RequestID = &call.Facts.RequestID
	}
	if call.Facts.User != nil {
		queued.UserID = &call.Facts.User.ID
	}
	begun := time.Now()
	if err := service.store.Enqueue(ctx, queued); err != nil {
		service.refused(function, functions.TriggerAsync, call.Facts.RequestID, begun, err)
		return "", err
	}
	service.wakeUp()
	return id, nil
}

func (service *Service) wakeUp() {
	select {
	case service.wake <- struct{}{}:
	default:
	}
}

// schedule asks for the calls that schedules name. Every instance does: the database keeps one.
func (service *Service) schedule(ctx context.Context) {
	// What was due while no instance ran is not made up for.
	last := time.Now()
	service.every(ctx, scheduleInterval, "start schedules", func(ctx context.Context) error {
		now := time.Now()
		var failures error
		for _, function := range service.known.Load().byName {
			if !function.Runs() {
				continue
			}
			for _, schedule := range function.Settings.Schedules {
				failures = errors.Join(failures, service.enqueueDue(ctx, function.Name, schedule, last, now))
			}
		}
		if failures == nil {
			last = now
			service.wakeUp()
		}
		return failures
	})
}

func (service *Service) enqueueDue(ctx context.Context, function string, schedule functions.Schedule, after, until time.Time) error {
	expression, err := cron.Parse(schedule.Cron)
	if err != nil {
		return err
	}
	zone, err := time.LoadLocation(schedule.Timezone)
	if err != nil {
		return err
	}
	minute, due := expression.Due(after, until, zone)
	if !due {
		return nil
	}
	payload, err := json.Marshal(scheduled{schedule.Cron, schedule.Timezone, schedule.Path, minute.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	err = service.store.EnqueueSchedule(ctx, secret.NewID(), function, schedule.Cron+" "+schedule.Timezone+" "+schedule.Path, minute, payload)
	if errors.Is(err, functions.ErrNotFound) {
		return nil
	}
	return err
}

// scheduled is the body of the call of a schedule.
type scheduled struct {
	Cron         string `json:"cron"`
	Timezone     string `json:"timezone"`
	Path         string `json:"path"`
	ScheduledFor string `json:"scheduled_for"`
}

// dispatch runs the calls nobody waits for, until ctx ends and those it started are done.
func (service *Service) dispatch(ctx context.Context) {
	places := make(chan struct{}, service.settings.Background)
	busy := &counter{byName: map[string]int{}}
	ticker := time.NewTicker(dispatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Every place taken means that no call is left.
			for range cap(places) {
				places <- struct{}{}
			}
			return
		case <-ticker.C:
		case <-service.wake:
		}
		for free := cap(places) - len(places); free > 0 && ctx.Err() == nil; free = cap(places) - len(places) {
			claimed, err := service.store.Claim(ctx, free, busy.full(service.known.Load().byName), service.settings.Maximums.Timeout+leaseMargin)
			if err != nil {
				if ctx.Err() == nil {
					service.logger.Error("take waiting calls", "error", err)
				}
				break
			}
			for _, queued := range claimed {
				places <- struct{}{}
				busy.add(queued.Function, 1)
				go func() {
					defer func() {
						busy.add(queued.Function, -1)
						<-places
						service.wakeUp()
					}()
					// A call that started goes to its end, even when the service stops.
					service.run(context.WithoutCancel(ctx), queued)
				}()
			}
			if len(claimed) < free {
				break
			}
		}
	}
}

// counter knows how many background calls each function has.
type counter struct {
	mutex  sync.Mutex
	byName map[string]int
}

func (counter *counter) add(name string, change int) {
	counter.mutex.Lock()
	defer counter.mutex.Unlock()
	if counter.byName[name] += change; counter.byName[name] == 0 {
		delete(counter.byName, name)
	}
}

// full names the functions that have as many calls as processes: theirs would only take the
// places of others.
func (counter *counter) full(known map[string]functions.Function) []string {
	counter.mutex.Lock()
	defer counter.mutex.Unlock()
	names := []string{}
	for name, count := range counter.byName {
		if function, found := known[name]; !found || !function.Runs() || count >= function.Settings.Processes {
			names = append(names, name)
		}
	}
	return names
}

func (service *Service) run(ctx context.Context, queued postgres.Queued) {
	putBack := func() {
		if err := service.store.PutBack(ctx, queued.ID, putBackDelay); err != nil {
			service.logger.Error("return a call to the queue", "execution", queued.ID, "error", err)
		}
	}
	function, err := service.Find(queued.Function)
	if err != nil {
		putBack()
		return
	}
	call, err := service.callOf(queued)
	begun := time.Now()
	finished := postgres.Finished{ID: queued.ID, Trigger: queued.Trigger, StartedAt: begun}
	if err != nil {
		service.logger.Error("read a waiting call", "execution", queued.ID, "error", err)
		service.finished(function, finished, sandbox.Facts{}, sandbox.Result{Failure: "functions_unavailable"})
		return
	}
	call.Facts.Trigger, call.Facts.Version, call.Facts.ExecutionID = queued.Trigger, *function.ActiveVersion, queued.ID
	done := make(chan sandbox.Result, 1)
	func() {
		// The runner cuts a client this way, and there is none here.
		defer func() {
			if cut := recover(); cut != nil && cut != http.ErrAbortHandler { //nolint:errorlint // The value of a panic, compared as net/http does.
				panic(cut)
			}
		}()
		err = service.runner.Invoke(ctx, target(function), call, &nobody{header: http.Header{}}, func(result sandbox.Result) { done <- result })
	}()
	if start, stopped := errors.AsType[*sandbox.StartError](err); stopped {
		service.finished(function, finished, call.Facts, sandbox.Result{Failure: sandbox.FailureCrashed, Cold: true, Duration: time.Since(begun), Output: start.Output})
		return
	}
	if err != nil {
		putBack()
		return
	}
	result := <-done
	// Nobody reads the answer: a function that answers with an error did not do its work.
	if result.Failure == "" && result.Status >= http.StatusInternalServerError {
		result.Failure = sandbox.FailureError
	}
	service.finished(function, finished, call.Facts, result)
}

func (service *Service) callOf(queued postgres.Queued) (sandbox.Call, error) {
	if queued.KeyID != nil {
		content, err := service.keys.Open(*queued.KeyID, queued.Sealed, "execution", queued.ID)
		if err != nil {
			return sandbox.Call{}, err
		}
		var stored kept
		if err := json.Unmarshal(content, &stored); err != nil {
			return sandbox.Call{}, err
		}
		return sandbox.Call{
			Method: stored.Method, Path: stored.Path, RawQuery: stored.Query, Header: stored.Header,
			Body: bytes.NewReader(stored.Body), ContentLength: int64(len(stored.Body)), Facts: stored.Facts, Depth: stored.Depth,
		}, nil
	}
	call := sandbox.Call{
		Method: http.MethodPost, Path: "/", Body: bytes.NewReader(queued.Payload), ContentLength: int64(len(queued.Payload)),
		Header: http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(queued.Payload))}},
	}
	if queued.Trigger == functions.TriggerSchedule {
		var payload scheduled
		if err := json.Unmarshal(queued.Payload, &payload); err != nil {
			return sandbox.Call{}, err
		}
		call.Path, call.Facts.ScheduledFor = payload.Path, payload.ScheduledFor
	}
	return call, nil
}

// nobody receives an answer that no one waits for.
type nobody struct{ header http.Header }

func (nobody *nobody) Header() http.Header               { return nobody.header }
func (nobody *nobody) WriteHeader(int)                   {}
func (nobody *nobody) Write(content []byte) (int, error) { return len(content), nil }
func (nobody *nobody) Fail(string)                       {}
