package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Caller is the signed-in user, as the function sees it.
type Caller struct {
	ID           string          `json:"id"`
	Role         string          `json:"role"`
	AAL          string          `json:"aal,omitempty"`
	IsAnonymous  bool            `json:"is_anonymous"`
	UserMetadata json.RawMessage `json:"user_metadata,omitempty"`
	AppMetadata  json.RawMessage `json:"app_metadata,omitempty"`
}

// Facts are what the platform tells the function about the call. The client cannot set them.
type Facts struct {
	User *Caller `json:"user"`
	// Trigger is what made the call: request, async, schedule or event.
	Trigger     string `json:"trigger"`
	RequestID   string `json:"requestId"`
	ExecutionID string `json:"executionId,omitempty"`
	Version     int    `json:"version"`
	// ScheduledFor is the minute a schedule named.
	ScheduledFor string `json:"scheduledFor,omitempty"`
}

// Call is one call of a function.
type Call struct {
	Method        string
	Path          string
	RawQuery      string
	Header        http.Header
	Body          io.Reader
	ContentLength int64
	Facts         Facts
	// Depth is the number of this call in a chain of functions.
	Depth int
	// Timeout is the longest the call may last, when it is shorter than the version's.
	Timeout time.Duration
}

// The errors of a call, as the API and the executions name them.
const (
	FailureError      = "function_error"
	FailureCrashed    = "function_crashed"
	FailureTimeout    = "function_timeout"
	FailureBackground = "background_failed"
	FailureTooLarge   = "payload_too_large"
	FailureCancelled  = "client_left"
)

// Result is what happened in a call that started.
type Result struct {
	// Failure is empty for a call that ended well.
	Failure  string
	Status   int
	Cold     bool
	Waited   time.Duration
	Duration time.Duration
	CPU      time.Duration
	// Memory is the most the process ever used.
	Memory int64
	Output string
}

// Answer receives what the function answers. Fail is called instead when nothing was sent yet.
type Answer interface {
	http.ResponseWriter
	Fail(failure string)
}

// Invoke runs a call and writes its answer. It returns once the answer is sent; the work the
// function left for later goes on, and done is called at its end, from another goroutine.
//
// An error means that the call did not start, and done is never called.
func (manager *Manager) Invoke(ctx context.Context, target Target, call Call, answer Answer, done func(Result)) error {
	one, err := manager.pool(target)
	if err != nil {
		return err
	}
	manager.calls.Add(1)
	asked := time.Now()
	box, cold, err := manager.take(ctx, one)
	if err != nil {
		manager.calls.Done()
		return err
	}
	begun := time.Now()
	result := Result{Cold: cold, Waited: begun.Sub(asked)}
	box.depth.Store(int64(call.Depth))

	limit := target.Settings.Timeout()
	if call.Timeout > 0 {
		limit = min(limit, call.Timeout)
	}
	// The client's own context counts only until the answer is sent.
	running, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	stopWatchingClient := context.AfterFunc(ctx, cancel)
	before := box.group.cpu()
	overCPU := watchCPU(running, cancel, box, before+target.Settings.CPU())

	sent, clean, failure := manager.exchange(running, box, call, answer, &result)
	stopWatchingClient()

	end := func() {
		defer manager.calls.Done()
		defer cancel()
		if clean {
			var ended bool
			if ended, clean = box.end(running); !ended && failure == "" {
				failure = FailureBackground
			}
		}
		if !clean && (failure == "" || failure == FailureCrashed || failure == FailureBackground) {
			failure = whyCut(ctx, running, box, overCPU)
		}
		result.Failure, result.Duration, result.Output = failure, time.Since(begun), box.output.take()
		result.CPU, result.Memory = box.group.cpu()-before, box.group.number("memory.peak")
		if clean {
			manager.giveBack(one, box)
		} else {
			// What a cut call left in the process is unknown: the process goes with it.
			manager.discard(one, box)
		}
		done(result)
	}
	if clean {
		one.ending.Add(1)
		go func() {
			defer one.ending.Add(-1)
			end()
		}()
		return nil
	}
	if !sent {
		if failure == FailureCrashed {
			failure = whyCut(ctx, running, box, overCPU)
		}
		answer.Fail(failure)
	}
	end()
	if sent {
		// The client must not take a partial body for a whole one.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func whyCut(client, running context.Context, box *process, overCPU <-chan struct{}) string {
	select {
	case <-overCPU:
		return FailureTimeout
	default:
	}
	switch {
	case errors.Is(running.Err(), context.DeadlineExceeded):
		return FailureTimeout
	case client.Err() != nil && box.alive():
		return FailureCancelled
	default:
		return FailureCrashed
	}
}

// watchCPU measures from outside the sandbox, so that a function that never yields is stopped too.
func watchCPU(running context.Context, cancel context.CancelFunc, box *process, limit time.Duration) <-chan struct{} {
	over := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-running.Done():
				return
			case <-ticker.C:
				if box.group.cpu() > limit {
					close(over)
					cancel()
					return
				}
			}
		}
	}()
	return over
}

// removedFromAnswers belong to the gateway or to the connection.
var removedFromAnswers = []string{"Set-Cookie", "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "X-Request-Id"}

// cleanAnswer removes the headers that a function may not send.
func cleanAnswer(header http.Header, upgraded bool) {
	for _, name := range removedFromAnswers {
		if !upgraded || name != "Connection" {
			header.Del(name)
		}
	}
	if !upgraded {
		header.Del("Upgrade")
	}
	for name := range header {
		if strings.HasPrefix(name, "Access-Control-") || strings.HasPrefix(name, "Baseveo-") || strings.HasPrefix(name, "X-Baseveo-") {
			header.Del(name)
		}
	}
}

// exchange sends the call once, never twice. It tells whether something was sent to the client,
// and whether the process can serve again.
func (manager *Manager) exchange(ctx context.Context, box *process, call Call, answer Answer, result *Result) (sent, clean bool, failure string) {
	request, err := http.NewRequestWithContext(ctx, call.Method, "http://function"+call.Path, call.Body)
	if err != nil {
		answer.Fail(FailureError)
		return true, true, FailureError
	}
	request.ContentLength, request.URL.RawQuery, request.Header = call.ContentLength, call.RawQuery, call.Header.Clone()
	facts, err := json.Marshal(call.Facts)
	if err != nil {
		return false, true, FailureError
	}
	request.Header.Set("Baseveo-Context", base64.StdEncoding.EncodeToString(facts))
	response, err := box.client.Do(request)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return false, false, FailureTooLarge
		}
		return false, false, FailureCrashed
	}
	defer func() { _ = response.Body.Close() }()
	if response.Header.Get("Baseveo-Error") != "" {
		answer.Fail(FailureError)
		return true, true, FailureError
	}
	result.Status = response.StatusCode
	upgraded := response.StatusCode == http.StatusSwitchingProtocols
	cleanAnswer(response.Header, upgraded)
	if upgraded {
		return manager.joinSocket(ctx, response, answer)
	}
	if response.ContentLength > manager.settings.Body {
		return false, false, FailureCrashed
	}
	for name, values := range response.Header {
		answer.Header()[name] = values
	}
	answer.WriteHeader(response.StatusCode)
	written, err := copyFlushing(answer, io.LimitReader(response.Body, manager.settings.Body+1))
	if err != nil || written > manager.settings.Body {
		return true, false, FailureCrashed
	}
	return true, true, ""
}

// copyFlushing passes a stream on as it comes.
func copyFlushing(answer http.ResponseWriter, body io.Reader) (int64, error) {
	controller := http.NewResponseController(answer)
	buffer := make([]byte, 32<<10)
	var written int64
	for {
		read, err := body.Read(buffer)
		if read > 0 {
			if _, writeErr := answer.Write(buffer[:read]); writeErr != nil {
				return written, writeErr
			}
			written += int64(read)
			if err == nil {
				_ = controller.Flush()
			}
		}
		if errors.Is(err, io.EOF) {
			return written, nil
		}
		if err != nil {
			return written, err
		}
	}
}

// joinSocket passes a WebSocket on until one side closes it or the time is over.
func (manager *Manager) joinSocket(ctx context.Context, response *http.Response, answer Answer) (sent, clean bool, failure string) {
	inside, ok := response.Body.(io.ReadWriteCloser)
	if !ok {
		return false, false, FailureCrashed
	}
	for name, values := range response.Header {
		answer.Header()[name] = values
	}
	controller := http.NewResponseController(answer)
	answer.WriteHeader(http.StatusSwitchingProtocols)
	client, buffered, err := controller.Hijack()
	if err != nil {
		return true, false, FailureCrashed
	}
	defer func() { _ = client.Close() }()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = inside.Close()
	})
	defer stop()
	ended := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(inside, buffered)
		ended <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, inside)
		ended <- struct{}{}
	}()
	<-ended
	_ = inside.Close()
	return true, ctx.Err() == nil, ""
}

// end waits for the work left for later and for the last lines of the call. It tells whether that
// work succeeded, and whether the process can serve again.
func (box *process) end(ctx context.Context) (succeeded, clean bool) {
	marked := box.output.expectEnd()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://function/", http.NoBody)
	if err != nil {
		return false, false
	}
	request.Header.Set("Baseveo-Control", "end")
	response, err := box.client.Do(request)
	if err != nil {
		return false, false
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	select {
	case <-marked:
	case <-time.After(outputDelay):
	}
	return response.Header.Get("Baseveo-Error") == "", response.StatusCode == http.StatusOK
}
