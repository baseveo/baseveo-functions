// Command functions runs the edge functions of a project, each process in a gVisor sandbox.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // A schedule names a time zone, whatever the image contains.

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/baseveo/baseveo-functions/internal/api"
	"github.com/baseveo/baseveo-functions/internal/config"
	"github.com/baseveo/baseveo-functions/internal/egress"
	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-functions/internal/secret"
	"github.com/baseveo/baseveo-functions/internal/service"
	"github.com/baseveo/baseveo-go/gatewayauth"
	"github.com/baseveo/baseveo-go/readiness"
	"github.com/baseveo/baseveo-go/requestid"
)

// version is set at build time (-ldflags "-X main.version=v1.2.3") by the release image, and
// reported by /healthz and /readyz.
var version = "dev"

const (
	program           = "/functions"
	readHeaderTimeout = 5 * time.Second
	maximumBody       = 10 << 20
	// shutdownTimeout is the longest call a client waits for, and a little more.
	shutdownTimeout = functions.MaximumAnswerTime + 5*time.Second
)

func main() {
	slog.SetDefault(slog.New(requestid.LogHandler(slog.NewTextHandler(os.Stderr, nil))))
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "serve":
		err = serve()
	case "inside":
		// The first process of a sandbox, not of the service.
		err = sandbox.Inside(os.Args[2:])
	case "healthcheck":
		err = readiness.Probe(context.Background(), config.Port(os.LookupEnv))
	case "reencrypt":
		err = reencrypt()
	case "check-settings":
		// The author of the functions reads this, not an operator.
		if err := checkSettings(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		err = fmt.Errorf("unknown command %q, use serve, healthcheck, reencrypt or check-settings", command)
	}
	if _, ended := errors.AsType[*exec.ExitError](err); ended && command == "inside" {
		// Deno has already said why, and the author of the function reads it.
		os.Exit(1)
	}
	if err != nil {
		slog.Error("functions stopped", "command", command, "error", err) //nolint:gosec // G706: the operator wrote the command.
		os.Exit(1)
	}
}

// checkSettings reads function.json files as a deployment would, with the default maximums, and
// reports every wrong one.
func checkSettings(files []string) error {
	var problems []error
	for _, file := range files {
		content, err := os.ReadFile(file) //nolint:gosec // The author names the files.
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if err := functions.CheckSettings(content, config.DefaultMaximums); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", file, err))
		}
	}
	return errors.Join(problems...)
}

// reencrypt encrypts every secret with the first key of FUNCTIONS_ENCRYPTION_KEYS. It can be
// stopped and started again, while the service runs.
func reencrypt() error {
	url, keys, err := config.Database(os.LookupEnv)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()
	count, err := service.Reencrypt(context.Background(), postgres.NewStore(pool), keys)
	slog.Info("secrets encrypted again", "count", count, "key", keys.Active())
	return err
}

func serve() error {
	if os.Getuid() == 0 {
		// The only step as root. What follows holds no capability and cannot get one back.
		if err := sandbox.DelegateCgroup(); err != nil {
			return refusal(err)
		}
		return sandbox.DropRoot([]string{program, "serve"})
	}
	settings, err := config.Load(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	if err := sandbox.CheckPrivileges(); err != nil {
		return refusal(err)
	}
	stopping, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.Default()

	pool, err := pgxpool.New(stopping, settings.DatabaseURL)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer pool.Close()
	if err := postgres.Migrate(stopping, pool); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	guard, err := gatewayauth.New(settings.GatewaySecret)
	if err != nil {
		return fmt.Errorf("create gateway guard: %w", err)
	}

	// A spare is for the functions that ask for nothing special.
	usual, err := functions.Settings{}.Complete(settings.Maximums)
	if err != nil {
		return fmt.Errorf("default settings of a function: %w", err)
	}

	store := postgres.NewStore(pool)
	var manager *sandbox.Manager
	var instance *service.Service
	instance = service.New(service.Settings{
		Maximums: settings.Maximums, AnonKey: settings.AnonKey, URL: "http://" + egress.APIHost,
		Background: max(1, settings.Processes/2), Retention: settings.Retention,
	}, store, settings.Keys, logger, func(load sandbox.Load) service.Runner {
		manager = sandbox.New(sandbox.Settings{
			Egress: egress.Settings{
				Gateway: settings.GatewayAddress, GatewayKey: secret.GatewayKey(settings.GatewaySecret),
				AllowedHosts: settings.AllowedHosts, Connections: 32, Refused: func() { instance.Metrics.ConnectionRefused() },
			},
			Processes: settings.Processes, Waiting: 100, Wait: 5 * time.Second,
			Spares: settings.Spares, SpareMemoryMiB: usual.MemoryMiB,
			Idle: 5 * time.Minute, Age: time.Hour, Body: maximumBody,
		}, load, logger)
		return manager
	})
	if err := probe(stopping, manager, settings.Maximums); err != nil {
		return refusal(fmt.Errorf("this host cannot isolate them: %w", err))
	}

	router := http.NewServeMux()
	router.Handle("GET /healthz", health())
	router.Handle("GET "+readiness.Path, readiness.NewHandler("functions", version, logger,
		readiness.Check{Name: "database", Run: store.Ping},
		readiness.Check{Name: "encryption_keys", Run: instance.CheckKeys},
	))
	router.Handle("/", guard.Wrap(api.NewHandler(instance, maximumBody, manager.Counts, logger).Routes()))
	server := &http.Server{Addr: ":" + settings.Port, Handler: requestid.Middleware(router), ReadHeaderTimeout: readHeaderTimeout}

	failed := make(chan error, 2)
	worked := make(chan struct{})
	go func() {
		defer close(worked)
		if err := instance.Run(stopping); err != nil {
			failed <- err
		}
	}()
	go manager.Sweep(stopping)
	go manager.KeepSpares(stopping)
	go func() {
		slog.Info("listening", "address", server.Addr, "processes", settings.Processes)
		failed <- server.ListenAndServe()
	}()
	select {
	case err := <-failed:
		return err
	case <-stopping.Done():
	}

	// No new call, then the end of those under way.
	ending, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err = server.Shutdown(ending)
	manager.Close(ending)
	select {
	case <-worked:
	case <-time.After(5 * time.Second):
	}
	writing, cancelWriting := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWriting()
	instance.Close(writing)
	return err
}

func refusal(err error) error {
	return fmt.Errorf("refusing to run functions: %w (see https://github.com/baseveo/baseveo-functions/blob/main/functions.md)", err)
}

// probe runs one sandbox to the end before any call is accepted.
func probe(ctx context.Context, manager *sandbox.Manager, maximums functions.Maximums) error {
	settings, err := functions.Settings{}.Complete(maximums)
	if err != nil {
		return err
	}
	begun := time.Now()
	err = manager.Try(ctx, sandbox.Target{Function: "probe", Settings: settings}, sandbox.Code{Bundle: []byte("export default () => new Response()")}, nil)
	if start, stopped := errors.AsType[*sandbox.StartError](err); stopped {
		return fmt.Errorf("%w: %s", err, start.Output)
	}
	if err == nil {
		slog.Info("this host isolates functions", "start", time.Since(begun).Round(time.Millisecond))
	}
	return err
}

func health() http.Handler {
	answer, _ := json.Marshal(map[string]string{"service": "functions", "status": "ok", "version": version})
	return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(append(answer, '\n'))
	})
}
