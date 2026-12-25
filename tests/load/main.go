// Command load measures edge functions on a real server, through its gateway, against the budgets of
// functions.md. Run it from another machine than the server:
//
//	URL=https://api.example.com ANON_KEY=... SERVICE_ROLE_KEY=... go run ./tests/load -report report.json
//
// It deploys functions named load-*, removes them at the end, and creates one user. The metrics of the
// report have the names that the release policy of Baseveo/.github asks for. A missed budget, or a
// part that did not run, ends with status 1.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// options say how long each part lasts. The defaults are those of the contract.
type options struct {
	url, machine, crash, watch, report string
	warm, cold, rate, burst, changes   int
	duration                           time.Duration
	trial                              bool
}

// report keeps what is needed to judge a run, and to do it again.
type report struct {
	Machine  string                  `json:"machine"`
	URL      string                  `json:"url"`
	Versions map[string]string       `json:"versions"`
	Command  []string                `json:"command"`
	Client   string                  `json:"client"`
	Started  time.Time               `json:"started"`
	Finished time.Time               `json:"finished"`
	Metrics  map[string]int64        `json:"metrics"`
	Samples  map[string]distribution `json:"samples"`
	Watched  []observation           `json:"watched,omitempty"`
	Missed   []string                `json:"missed"`
}

// observation is the output of the -watch command, such as the memory of the containers.
type observation struct {
	At     time.Time `json:"at"`
	Output string    `json:"output"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var chosen options
	flag.StringVar(&chosen.url, "url", os.Getenv("URL"), "address of the gateway, URL by default")
	flag.StringVar(&chosen.machine, "machine", "reference", "budgets to apply: reference or small")
	flag.IntVar(&chosen.warm, "warm", 10_000, "warm calls to measure, with a key and again signed in")
	flag.IntVar(&chosen.cold, "cold", 500, "cold starts to measure")
	flag.IntVar(&chosen.changes, "changes", 10, "changes of version to measure, each way")
	flag.IntVar(&chosen.burst, "burst", 100, "calls sent at once")
	flag.IntVar(&chosen.rate, "rate", 0, "calls per second of the long run; 0: a little above the budget")
	flag.DurationVar(&chosen.duration, "duration", time.Hour, "length of the long run")
	flag.StringVar(&chosen.crash, "crash", "", "command that kills the service of functions on the server, which must start again by itself")
	flag.StringVar(&chosen.watch, "watch", "", "command whose output is kept every minute of the long run, such as docker stats on the server")
	flag.BoolVar(&chosen.trial, "trial", false, "only try this tool: missed budgets are named and do not fail")
	flag.StringVar(&chosen.report, "report", "", "file for the report")
	flag.Parse()
	limits, known := budgets[chosen.machine]
	if !known {
		return fmt.Errorf("-machine is reference or small, not %q", chosen.machine)
	}
	if chosen.warm < 1 || chosen.cold < 1 || chosen.changes < 1 || chosen.burst < 1 || chosen.rate < 0 || chosen.duration < time.Second {
		return errors.New("every part needs at least one measure, and the long run one second")
	}
	if chosen.rate == 0 {
		// The clock of the client is not perfect: aiming at the budget itself would miss it.
		chosen.rate = int(limits.minimums["successful_rps"] * 102 / 100)
	}
	target, err := newProject(chosen.url, os.Getenv("ANON_KEY"), os.Getenv("SERVICE_ROLE_KEY"))
	if err != nil {
		return err
	}

	result := report{
		Machine: chosen.machine, URL: chosen.url, Command: os.Args[1:], Started: time.Now().UTC(),
		Client: fmt.Sprintf("%s/%s, %d CPUs", runtime.GOOS, runtime.GOARCH, runtime.NumCPU()),
		// Not null in the report when there is none.
		Metrics: map[string]int64{}, Samples: map[string]distribution{}, Missed: []string{},
	}
	if result.Versions, err = target.versions(ctx); err != nil {
		return err
	}
	defer target.clean()
	if err := measure(ctx, target, chosen, &result); err != nil {
		return err
	}
	result.Finished = time.Now().UTC()
	result.Missed = append(result.Missed, limits.missed(result.Metrics)...)

	if err := write(chosen.report, result); err != nil {
		return err
	}
	if len(result.Missed) > 0 {
		missed := fmt.Errorf("budgets of the %s machine not met:\n  %s", chosen.machine, strings.Join(result.Missed, "\n  "))
		if chosen.trial {
			fmt.Println("a trial, which proves nothing:", missed)
			return nil
		}
		return missed
	}
	fmt.Println("every budget of the", chosen.machine, "machine is met")
	return nil
}

func measure(ctx context.Context, target *project, chosen options, result *report) error {
	parts := []struct {
		name string
		run  func(context.Context, *project, options, *report) error
	}{
		{"latency", latency}, {"changes of version", versionChanges}, {"calls at once", bursts},
		{"long run", longRun}, {"crash", crash},
	}
	for _, part := range parts {
		fmt.Printf("%s %s\n", time.Now().Format(time.TimeOnly), part.name)
		if err := part.run(ctx, target, chosen, result); err != nil {
			return fmt.Errorf("%s: %w", part.name, err)
		}
	}
	return nil
}

func write(path string, result report) error {
	content, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the report: %w", err)
	}
	content = append(content, '\n')
	if path == "" {
		_, err = os.Stdout.Write(content)
	} else {
		err = os.WriteFile(path, content, 0o600)
	}
	if err != nil {
		return fmt.Errorf("write the report: %w", err)
	}
	return nil
}

// shell runs a command that the operator gave.
func shell(ctx context.Context, command string) (string, error) {
	output, err := exec.CommandContext(ctx, "sh", "-c", command).CombinedOutput() // #nosec G204 -- The operator's own command.
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", command, err, output)
	}
	return string(output), nil
}
