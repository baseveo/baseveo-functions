package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// settled is longer than the 5 seconds in which every instance follows a change.
const settled = 6 * time.Second

// rest is long enough for the server to be quiet, and for a sandbox to be started ahead.
const rest = time.Second

func latency(ctx context.Context, target *project, chosen options, result *report) error {
	if _, err := target.deploy(ctx, "load-warm", "warm", 4); err != nil {
		return err
	}
	user, err := target.signIn(ctx)
	if err != nil {
		return err
	}
	for name, headers := range map[string]map[string]string{"warm": nil, "auth": user} {
		durations := make([]time.Duration, 0, chosen.warm)
		for len(durations) < chosen.warm {
			answer := target.call(ctx, "load-warm", headers)
			if answer.status != http.StatusOK {
				return fmt.Errorf("a call answered %d", answer.status)
			}
			if !answer.first {
				durations = append(durations, answer.duration)
			}
		}
		distributionOf(durations).keep(name, result)
	}
	if err := coldStarts(ctx, target, "cold", chosen.cold, 0, result); err != nil {
		return err
	}
	if err := coldStarts(ctx, target, "cold_quiet", chosen.cold, rest, result); err != nil {
		return err
	}
	// A sandbox started ahead has no declared destination, so that this version starts its own.
	return coldStarts(ctx, target, "cold_alone", chosen.cold, rest, result, "example.com:443")
}

// coldStarts changes a secret before each call: the service then replaces the processes of the
// function. The function itself says that its process is new. pause comes before each call.
func coldStarts(ctx context.Context, target *project, name string, count int, pause time.Duration, result *report, tcp ...string) error {
	if _, err := target.deploy(ctx, "load-cold", "cold", 1, tcp...); err != nil {
		return err
	}
	durations := make([]time.Duration, 0, count)
	for round := 0; len(durations) < count; round++ {
		if round > 2*count+10 {
			return errors.New("a new secret does not replace the processes of the function")
		}
		change := map[string]any{"secrets": map[string]string{"ROUND": strconv.Itoa(round)}}
		if err := target.admin(ctx, http.MethodPatch, "load-cold/secrets", change, nil); err != nil {
			return err
		}
		time.Sleep(pause)
		answer := target.call(ctx, "load-cold", nil)
		if answer.status != http.StatusOK {
			return fmt.Errorf("a cold call answered %d", answer.status)
		}
		if answer.first {
			durations = append(durations, answer.duration)
		}
	}
	distributionOf(durations).keep(name, result)
	return nil
}

// versionChanges measures until when an old version still answers, whatever the instance.
func versionChanges(ctx context.Context, target *project, chosen options, result *report) error {
	older, err := target.deploy(ctx, "load-change", "older", 4)
	if err != nil {
		return err
	}
	newer, err := target.deploy(ctx, "load-change", "newer", 4)
	if err != nil {
		return err
	}
	if older == newer {
		return errors.New("the second deployment made no new version")
	}
	time.Sleep(settled)
	var back, forward time.Duration
	for range chosen.changes {
		for _, version := range []string{older, newer} {
			begun := time.Now()
			number, _ := strconv.Atoi(version)
			if err := target.admin(ctx, http.MethodPost, "load-change/activate", map[string]int{"version": number}, nil); err != nil {
				return err
			}
			last := time.Now()
			for end := last.Add(settled); time.Now().Before(end); {
				sent := time.Now()
				answer := target.call(ctx, "load-change", nil)
				if answer.status != http.StatusOK {
					return fmt.Errorf("a call answered %d during a change of version", answer.status)
				}
				if answer.version != version {
					last = sent
				}
				time.Sleep(5 * time.Millisecond)
			}
			if version == older {
				back = max(back, last.Sub(begun))
			} else {
				forward = max(forward, last.Sub(begun))
			}
		}
	}
	result.Metrics["rollback_ms"], result.Metrics["propagation_ms"] = milliseconds(back), milliseconds(forward)
	fmt.Printf("  slowest change: %d ms forward, %d ms back\n", milliseconds(forward), milliseconds(back))
	return nil
}

// milliseconds rounds up, as every limit is a maximum.
func milliseconds(duration time.Duration) int64 {
	return int64((duration + time.Millisecond - 1) / time.Millisecond)
}

// bursts sends many calls at once, and checks that the rest of the project still answers.
func bursts(ctx context.Context, target *project, chosen options, result *report) error {
	const rounds = 10
	refused, worst, unanswered := 0, 0, 0
	for range rounds {
		answers := make([]answer, chosen.burst)
		var group sync.WaitGroup
		for index := range answers {
			group.Go(func() { answers[index] = target.call(ctx, "load-warm", nil) })
		}
		if err := target.must(ctx, http.MethodGet, "/auth/v1/healthz", nil, nil, nil); err != nil {
			unanswered++
		}
		group.Wait()
		failed := 0
		for _, answer := range answers {
			if answer.status != http.StatusOK {
				failed++
			}
		}
		refused += failed
		worst = max(worst, failed)
	}
	result.Metrics["concurrent"] = int64(chosen.burst - worst)
	fmt.Printf("  %d times %d calls at once: %d refused\n", rounds, chosen.burst, refused)
	if unanswered > 0 {
		result.Missed = append(result.Missed, fmt.Sprintf("auth did not answer during %d of %d bursts", unanswered, rounds))
	}
	return nil
}

func longRun(ctx context.Context, target *project, chosen options, result *report) error {
	watching, stop := context.WithCancel(ctx)
	defer stop()
	var observations sync.WaitGroup
	if chosen.watch != "" {
		observations.Go(func() { result.Watched = watch(watching, chosen.watch) })
	}
	sent := flow(ctx, target, chosen.rate, chosen.duration, nil)
	stop()
	observations.Wait()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("interrupted: %w", err)
	}
	durations := make([]time.Duration, 0, len(sent))
	statuses := map[int]int{}
	internal := 0
	for _, one := range sent {
		statuses[one.answer.status]++
		switch {
		case one.answer.status == http.StatusOK:
			durations = append(durations, one.answer.duration)
		case one.answer.status == 0 || one.answer.status >= http.StatusInternalServerError:
			internal++
		}
	}
	seconds := int64(chosen.duration / time.Second)
	result.Metrics["seconds"] = seconds
	result.Metrics["successful_rps"] = int64(len(durations)) / seconds
	// Rounded up: one error in a short run is not none.
	result.Metrics["internal_errors_ppm"] = (int64(internal)*1_000_000 + int64(len(sent)) - 1) / int64(len(sent))
	result.Samples["load"] = distributionOf(durations)
	fmt.Printf("  %d calls in %s, by status (0: no answer): %v; p99 %.1f ms\n", len(sent), chosen.duration, statuses, float64(result.Samples["load"].P99)/1000)
	return nil
}

// watch keeps the output of a command, now and then every minute.
func watch(ctx context.Context, command string) []observation {
	var kept []observation
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		output, err := shell(ctx, command)
		if ctx.Err() != nil {
			return kept
		}
		if err != nil {
			output = err.Error()
		}
		kept = append(kept, observation{At: time.Now().UTC(), Output: output})
		select {
		case <-ctx.Done():
			return kept
		case <-ticker.C:
		}
	}
}

// crash kills the service under the same load, and measures until the last call that failed.
func crash(ctx context.Context, target *project, chosen options, result *report) error {
	if chosen.crash == "" {
		fmt.Println("  left out: no -crash command")
		return nil
	}
	const before, after = 5 * time.Second, 30 * time.Second
	var killed time.Time
	var failure error
	sent := flow(ctx, target, chosen.rate, before+after, func() {
		time.Sleep(before)
		killed = time.Now()
		_, failure = shell(ctx, chosen.crash)
	})
	if failure != nil {
		return failure
	}
	last, failed := killed, 0
	for _, one := range sent {
		if one.answer.status == http.StatusOK || one.at.Before(killed) {
			continue
		}
		failed++
		if one.at.After(last) {
			last = one.at
		}
	}
	if failed == 0 {
		return errors.New("no call failed: the command did not kill the service")
	}
	result.Metrics["recovery_ms"] = milliseconds(last.Sub(killed))
	fmt.Printf("  %d calls failed, the last one %d ms after the crash\n", failed, milliseconds(last.Sub(killed)))
	return nil
}

type sending struct {
	at     time.Time
	answer answer
}

// flow sends calls at a steady rate, whether or not the previous ones were answered: a slow server
// gets no rest. meanwhile, if any, runs beside it.
func flow(ctx context.Context, target *project, rate int, duration time.Duration, meanwhile func()) []sending {
	sent := make([]sending, int(duration/time.Second)*rate)
	var group sync.WaitGroup
	if meanwhile != nil {
		group.Go(meanwhile)
	}
	begun := time.Now()
	for index := range sent {
		at := begun.Add(time.Duration(index) * time.Second / time.Duration(rate))
		time.Sleep(time.Until(at))
		if ctx.Err() != nil {
			break
		}
		group.Go(func() { sent[index] = sending{at: time.Now(), answer: target.call(ctx, "load-warm", nil)} })
	}
	group.Wait()
	return sent
}
