package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
)

// A spare is a sandbox started ahead, for no function yet: gVisor and Deno run, and wait. It holds
// no code and no secret. The first function that needs a process gets it, and keeps it until its
// end: a sandbox never serves two functions.

const (
	// contextSpare is the entry point that waits for its function, in sandbox/spare.js.
	contextSpare = "spare"
	// spareInterval is how often missing spares are looked for, besides after each use.
	spareInterval = time.Second
	// spareDelay is how long none is started after one that failed.
	spareDelay = 30 * time.Second
	// spareStart is how long a spare may take to start before a call that needs its place stops an
	// idle process instead.
	spareStart = time.Second
)

// spare is in Manager.spares from the moment its start begins, so that a call can wait for the
// end of a start under way rather than begin its own.
type spare struct {
	begun time.Time
	ready chan struct{} // closed once box is set, or the start has failed
	box   *process
}

func (one *spare) isReady() bool {
	select {
	case <-one.ready:
		return true
	default:
		return false
	}
}

// fitsSpare tells whether a spare can become a process of this version. What a sandbox gets when
// it starts cannot change later: another size of memory, other addresses, another entry point.
func (manager *Manager) fitsSpare(settings functions.Settings, environment map[string]string) bool {
	if manager.settings.Spares == 0 || settings.Context != functions.ContextProcess || len(settings.TCP) > 0 || settings.MemoryMiB != manager.settings.SpareMemoryMiB {
		return false
	}
	for name := range environment {
		if readAtStart(name) {
			return false
		}
	}
	return true
}

// readAtStart tells whether Deno, or a library under it, may read a variable only when it starts.
func readAtStart(name string) bool {
	name = strings.ToUpper(name)
	switch name {
	case "PATH", "HOME", "TMPDIR", "TZ", "LANG", "LANGUAGE", "NO_COLOR", "FORCE_COLOR", "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS", "NODE_DEBUG", "NODE_V8_COVERAGE":
		return true
	}
	return strings.HasSuffix(name, "_PROXY") || slices.ContainsFunc([]string{"DENO_", "LC_", "LD_", "OTEL_", "RUST_", "SSL_", "V8_"}, func(prefix string) bool {
		return strings.HasPrefix(name, prefix)
	})
}

// KeepSpares starts the spares that are missing, until ctx ends. They only take places that
// nothing uses.
func (manager *Manager) KeepSpares(ctx context.Context) {
	if manager.settings.Spares == 0 {
		return
	}
	ticker := time.NewTicker(spareInterval)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil && manager.startSpare() { //nolint:revive // The condition does the work.
		}
		select {
		case <-ctx.Done():
			return
		case <-manager.spareTaken:
		case <-ticker.C:
		}
	}
}

// startSpare begins the start of one spare, and tells whether another may be missing.
func (manager *Manager) startSpare() bool {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	if manager.closed || time.Now().Before(manager.spareAfter) {
		return false
	}
	// One that stopped by itself is of no use: it only holds a place.
	manager.spares = slices.DeleteFunc(manager.spares, func(one *spare) bool {
		dead := one.isReady() && !one.box.alive()
		if dead {
			manager.calls.Go(func() { manager.drop(one.box) })
		}
		return dead
	})
	if len(manager.spares) >= manager.settings.Spares {
		return false
	}
	select {
	case manager.total <- struct{}{}:
	default:
		return false
	}
	one := &spare{begun: time.Now(), ready: make(chan struct{})}
	manager.spares = append(manager.spares, one)
	// Close waits for the start: it then finds the process among the live ones.
	manager.calls.Go(func() { manager.fill(one) })
	return true
}

func (manager *Manager) fill(one *spare) {
	settings := functions.Settings{Context: contextSpare, MemoryMiB: manager.settings.SpareMemoryMiB}
	box, err := manager.launch(context.Background(), Target{Function: contextSpare, Settings: settings}, "", nil)
	manager.mutex.Lock()
	if err != nil {
		manager.spares = slices.DeleteFunc(manager.spares, func(other *spare) bool { return other == one })
		manager.spareAfter = time.Now().Add(spareDelay)
		<-manager.total
	}
	one.box = box
	close(one.ready)
	manager.mutex.Unlock()
	if err != nil {
		manager.logger.Error("a process did not start ahead", "error", err)
	}
}

// takeSpare gives a spare to the caller alone, with its place in manager.total, or nil. When only
// starts under way are left, it waits for the oldest: a new start would end later. It waits no longer than the call may.
func (manager *Manager) takeSpare(ctx context.Context, timeout <-chan time.Time) (*process, error) {
	for {
		manager.mutex.Lock()
		if len(manager.spares) == 0 {
			manager.mutex.Unlock()
			return nil, nil
		}
		index := max(0, slices.IndexFunc(manager.spares, (*spare).isReady))
		one := manager.spares[index]
		manager.spares = slices.Delete(manager.spares, index, index+1)
		manager.mutex.Unlock()
		select {
		case manager.spareTaken <- struct{}{}:
		default:
		}
		select {
		case <-one.ready:
		case <-timeout:
			manager.putBack(one)
			return nil, ErrUnavailable
		case <-ctx.Done():
			manager.putBack(one)
			return nil, ctx.Err()
		}
		if one.box == nil {
			continue
		}
		if one.box.alive() {
			return one.box, nil
		}
		manager.drop(one.box)
	}
}

// putBack leaves to another call a spare that nothing was given to.
func (manager *Manager) putBack(one *spare) {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	// A start that failed has given its place back already.
	if !one.isReady() || one.box != nil {
		manager.spares = append(manager.spares, one)
	}
}

// spareSoon tells whether a spare will be ready in a moment, and its place with it.
func (manager *Manager) spareSoon() bool {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	return slices.ContainsFunc(manager.spares, func(one *spare) bool { return !one.isReady() && time.Since(one.begun) < spareStart })
}

// evictSpare stops a spare whose place a call needs.
func (manager *Manager) evictSpare() bool {
	manager.mutex.Lock()
	index := slices.IndexFunc(manager.spares, (*spare).isReady)
	if index < 0 {
		manager.mutex.Unlock()
		return false
	}
	one := manager.spares[index]
	manager.spares = slices.Delete(manager.spares, index, index+1)
	manager.mutex.Unlock()
	manager.drop(one.box)
	return true
}

// adopt makes a spare a process of a version: it gets the code and the environment, once, and
// loads the function.
func (box *process) adopt(ctx context.Context, code string, environment map[string]string) error {
	if err := linkCode(code, box.folder+"/function"); err != nil {
		return err
	}
	content, err := json.Marshal(environment)
	if err != nil {
		return err
	}
	// Its age counts from here: it did nothing before.
	box.startedAt = time.Now()
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://function/", bytes.NewReader(content))
	if err != nil {
		return err
	}
	request.Header.Set("Baseveo-Control", "start")
	response, err := box.client.Do(request)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<10))
		_ = response.Body.Close()
		if response.StatusCode == http.StatusOK {
			return nil
		}
		return NewStartError(box.output.take())
	}
	// It wrote why before it stopped.
	select {
	case <-box.exited:
		return NewStartError(box.output.take())
	case <-ctx.Done():
		return &StartError{Output: box.output.take(), cause: fmt.Errorf("the function did not start in time: %w", ctx.Err())}
	}
}

// linkCode puts the files of a version in the folder that a spare already sees, without a copy.
func linkCode(from, to string) error {
	if from == "" {
		return errors.New("no code to link")
	}
	return filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(from, path)
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			return os.Mkdir(filepath.Join(to, name), 0o700)
		}
		return os.Link(path, filepath.Join(to, name)) //nolint:gosec // G122: only this service writes in these folders.
	})
}
