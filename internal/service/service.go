// Package service runs the functions of a project: the calls that come, those that wait, those of
// the schedules, and the changes of their administration.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-functions/internal/secret"
)

const (
	// refreshInterval is how fast an instance follows the changes made on another one.
	refreshInterval = 2 * time.Second
	// maximumStaleness is how long calls go on without news from the database: past it, a function
	// that was disabled could still run.
	maximumStaleness = 30 * time.Second
	forgetInterval   = time.Minute
	// keptExecutions is how many ended calls of each function stay.
	keptExecutions = 10_000
)

// Runner runs functions in sandboxes.
type Runner interface {
	Invoke(ctx context.Context, target sandbox.Target, call sandbox.Call, answer sandbox.Answer, done func(sandbox.Result)) error
	Try(ctx context.Context, target sandbox.Target, code sandbox.Code, values map[string]string) error
	Retire(keep func(function string, version int, revision int64) bool)
}

// Settings are the operator's.
type Settings struct {
	Maximums functions.Maximums
	AnonKey  string
	// URL is where functions call the project's API.
	URL string
	// Background is how many calls nobody waits for run at once, so that requests keep places.
	Background int
	Retention  time.Duration
}

// Service is one instance.
type Service struct {
	settings Settings
	store    *postgres.Store
	keys     *secret.Keys
	runner   Runner
	logger   *slog.Logger
	recorder *recorder
	Metrics  *Metrics

	known     atomic.Pointer[snapshot]
	refreshes sync.Mutex
	wake      chan struct{}
}

type snapshot struct {
	byName map[string]functions.Function
	at     time.Time
}

// New returns a service that knows no function yet: see Run. runner is given by connect, because
// it loads its code from the service.
func New(settings Settings, store *postgres.Store, keys *secret.Keys, logger *slog.Logger, connect func(sandbox.Load) Runner) *Service {
	service := &Service{settings: settings, store: store, keys: keys, logger: logger, wake: make(chan struct{}, 1), Metrics: newMetrics()}
	service.recorder = newRecorder(store, logger, service.Metrics)
	service.runner = connect(service.load)
	service.known.Store(&snapshot{})
	return service
}

// Run follows the database, runs what waits and what schedules name, and cleans up, until ctx ends.
func (service *Service) Run(ctx context.Context) error {
	if err := service.Refresh(ctx); err != nil {
		return fmt.Errorf("read functions: %w", err)
	}
	var running sync.WaitGroup
	running.Go(func() { service.every(ctx, refreshInterval, "read functions", service.Refresh) })
	running.Go(func() { service.every(ctx, forgetInterval, "clean executions", service.clean) })
	running.Go(func() { service.schedule(ctx) })
	running.Go(func() { service.dispatch(ctx) })
	running.Wait()
	return nil
}

// Close keeps what is known of the calls that ended.
func (service *Service) Close(ctx context.Context) { service.recorder.close(ctx) }

func (service *Service) every(ctx context.Context, interval time.Duration, name string, work func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := work(ctx); err != nil && ctx.Err() == nil {
				service.logger.Error(name, "error", err)
			}
		}
	}
}

// Refresh reads which functions there are, and stops the processes of what changed.
func (service *Service) Refresh(ctx context.Context) error {
	// One at a time, so that an older reading never replaces a newer one.
	service.refreshes.Lock()
	defer service.refreshes.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	begun := time.Now()
	list, err := service.store.List(ctx)
	if err != nil {
		return err
	}
	next := &snapshot{byName: make(map[string]functions.Function, len(list)), at: begun}
	for _, function := range list {
		next.byName[function.Name] = function
	}
	service.known.Store(next)
	service.Metrics.keep(next.byName)
	service.runner.Retire(func(name string, version int, revision int64) bool {
		function, found := next.byName[name]
		return found && function.Runs() && *function.ActiveVersion == version && function.Revision == revision
	})
	return nil
}

func (service *Service) clean(ctx context.Context) error {
	lost, err := service.store.FailLost(ctx)
	if lost > 0 {
		service.logger.Warn("calls lost with their instance", "count", lost)
	}
	return errors.Join(err, service.store.Forget(ctx, service.settings.Retention, keptExecutions))
}

// Find gives a function that can be called now.
func (service *Service) Find(name string) (functions.Function, error) {
	known := service.known.Load()
	if time.Since(known.at) > maximumStaleness {
		// Only a known name: callers choose the others, and could make the metrics grow.
		if _, found := known.byName[name]; found {
			service.Metrics.refused(name, functions.TriggerRequest, reasonUnavailable)
		}
		return functions.Function{}, sandbox.ErrUnavailable
	}
	function, found := known.byName[name]
	if !found || !function.Runs() {
		return functions.Function{}, functions.ErrNotFound
	}
	return function, nil
}

func target(function functions.Function) sandbox.Target {
	return sandbox.Target{Function: function.Name, Version: *function.ActiveVersion, Revision: function.Revision, Settings: *function.Settings}
}

// load gives a process its code and its environment.
func (service *Service) load(ctx context.Context, target sandbox.Target) (sandbox.Code, map[string]string, error) {
	content, err := service.store.Content(ctx, target.Function, target.Version)
	if err != nil {
		return sandbox.Code{}, nil, err
	}
	values, err := service.environment(ctx, target.Function)
	return code(content), values, err
}

func code(content postgres.Upload) sandbox.Code {
	return sandbox.Code{Bundle: content.Bundle, TypeScript: content.TypeScript, Assets: content.Assets}
}

func (service *Service) environment(ctx context.Context, name string) (map[string]string, error) {
	sealed, err := service.store.SealedSecrets(ctx, name)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(sealed)+2)
	for _, one := range sealed {
		value, err := service.keys.Open(one.KeyID, one.Sealed, "secret", one.Function, one.Name)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", one.Name, err)
		}
		values[one.Name] = string(value)
	}
	values["BASEVEO_URL"], values["BASEVEO_ANON_KEY"] = service.settings.URL, service.settings.AnonKey
	return values, nil
}

// CheckKeys tells whether every value of the database can still be read.
func (service *Service) CheckKeys(ctx context.Context) error {
	used, err := service.store.KeyIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range used {
		if !service.keys.Has(id) {
			return fmt.Errorf("%w: %s", secret.ErrUnknownKey, id)
		}
	}
	return nil
}

// Reencrypt encrypts every secret again with the active key, and tells how many it changed.
func Reencrypt(ctx context.Context, store *postgres.Store, keys *secret.Keys) (count int, err error) {
	for {
		found, err := store.Reencrypt(ctx, keys.Active(), func(sealed postgres.SealedSecret) (postgres.SealedSecret, error) {
			value, err := keys.Open(sealed.KeyID, sealed.Sealed, "secret", sealed.Function, sealed.Name)
			if err != nil {
				return sealed, fmt.Errorf("secret %s of %s: %w", sealed.Name, sealed.Function, err)
			}
			return seal(keys, sealed.Function, sealed.Name, value), nil
		})
		if err != nil || !found {
			return count, err
		}
		count++
	}
}

func seal(keys *secret.Keys, function, name string, value []byte) postgres.SealedSecret {
	keyID, sealed := keys.Seal(value, "secret", function, name)
	return postgres.SealedSecret{Function: function, Name: name, KeyID: keyID, Sealed: sealed, Fingerprint: keys.Fingerprint(value, function, name)}
}
