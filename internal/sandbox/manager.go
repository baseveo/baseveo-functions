package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/baseveo/baseveo-functions/internal/egress"
	"github.com/baseveo/baseveo-functions/internal/functions"
)

var (
	// ErrBusy means that the function has too many calls: this one did not start.
	ErrBusy = errors.New("the function is busy")
	// ErrUnavailable means that the service cannot run this call now: it did not start.
	ErrUnavailable = errors.New("functions are unavailable")
)

// Target is the exact version a call runs. Revision changes with its secrets too, so that no
// process survives a change.
type Target struct {
	Function string
	Version  int
	Revision int64
	Settings functions.Settings
}

// endingDelay is how long a call waits for a process about to be free before it starts another.
const endingDelay = 20 * time.Millisecond

type key struct {
	function string
	version  int
	revision int64
}

func (target Target) key() key { return key{target.Function, target.Version, target.Revision} }

// Load gives what a process of target needs. It is asked only when one starts.
type Load func(ctx context.Context, target Target) (Code, map[string]string, error)

// Settings are the operator's.
type Settings struct {
	Egress egress.Settings
	// Processes is how many sandboxes run at once, all functions together.
	Processes int
	// Waiting is how many calls of one function may wait.
	Waiting int
	// Wait is the longest wait for a process.
	Wait time.Duration
	// Idle is how long an unused process stays.
	Idle time.Duration
	// Age is how long a process serves before another one replaces it.
	Age time.Duration
	// Spares is how many sandboxes wait for a function, started ahead, when there is room.
	Spares int
	// SpareMemoryMiB is their memory: only the versions that ask for as much can use them.
	SpareMemoryMiB int
	// Body bounds a request and an answer.
	Body int64
}

// pool holds the processes of one version.
type pool struct {
	target  Target
	slots   chan struct{} // one for each process
	idle    chan *process
	waiting chan struct{}
	retired bool // guarded by Manager.mutex
	// ending counts the processes whose answer is sent and whose call is not over yet.
	ending atomic.Int32
	// folder is where its code is.
	folder string

	codeOnce sync.Once
	code     string
	codeErr  error
	values   map[string]string
}

// Manager starts, reuses and stops the processes of every function.
type Manager struct {
	settings Settings
	load     Load
	logger   *slog.Logger
	total    chan struct{}
	calls    sync.WaitGroup

	mutex  sync.Mutex
	pools  map[key]*pool
	live   map[*process]struct{}
	closed bool
	counts Counts
	spares []*spare
	// spareAfter is when the next spare may start.
	spareAfter time.Time

	spareTaken chan struct{}
}

// Counts are what the metrics show of the processes.
type Counts struct {
	Live, Started, Failed, Discarded, Waiting int
	// Busy are the live ones that serve a call, and Maximum is how many may live.
	Busy, Maximum int
	// Spare are the live ones that wait for a function, and Adopted is how many got one.
	Spare, Adopted int
	// Memory is what the live ones use now, in bytes.
	Memory int64
}

// New returns a manager that runs nothing yet.
func New(settings Settings, load Load, logger *slog.Logger) *Manager {
	return &Manager{
		settings: settings, load: load, logger: logger,
		total: make(chan struct{}, settings.Processes), pools: map[key]*pool{}, live: map[*process]struct{}{},
		spareTaken: make(chan struct{}, 1),
	}
}

// pool gives the pool of a version, with a place in its queue that take gives back.
func (manager *Manager) pool(target Target) (*pool, error) {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	if manager.closed {
		return nil, ErrUnavailable
	}
	one := manager.pools[target.key()]
	if one == nil {
		processes := target.Settings.Processes
		one = &pool{
			target: target, slots: make(chan struct{}, processes), idle: make(chan *process, processes),
			waiting: make(chan struct{}, manager.settings.Waiting),
			// Never a path that an earlier pool of the same version may still be removing.
			folder: filepath.Join(folderRoot, "code-"+target.Function+"-"+strconv.FormatInt(started.Add(1), 10)),
		}
		manager.pools[target.key()] = one
	}
	// Counted while the lock is held, so that the files of a version stay as long as a call may
	// start a process of it.
	select {
	case one.waiting <- struct{}{}:
		return one, nil
	default:
		return nil, ErrBusy
	}
}

// Retire stops the processes of every version for which keep is false. Those that serve end their
// call first.
func (manager *Manager) Retire(keep func(function string, version int, revision int64) bool) {
	manager.mutex.Lock()
	var gone []*pool
	for id, one := range manager.pools {
		if !keep(id.function, id.version, id.revision) {
			one.retired = true
			delete(manager.pools, id)
			gone = append(gone, one)
		}
	}
	manager.mutex.Unlock()
	for _, one := range gone {
		manager.drain(one)
	}
}

func (manager *Manager) drain(one *pool) {
	for {
		select {
		case box := <-one.idle:
			manager.discard(one, box)
		default:
			manager.removeCode(one)
			return
		}
	}
}

// removeCode deletes the files of a retired version, once nothing uses them.
func (manager *Manager) removeCode(one *pool) {
	manager.mutex.Lock()
	unused := one.retired && len(one.slots) == 0 && len(one.waiting) == 0
	manager.mutex.Unlock()
	if unused {
		_ = os.RemoveAll(one.folder)
	}
}

// forget removes the code and the secrets of the versions without a process: every function ever
// called would otherwise keep its files in memory. The next call reads them again.
func (manager *Manager) forget() {
	manager.mutex.Lock()
	var unused []*pool
	for id, one := range manager.pools {
		if len(one.slots) == 0 && len(one.waiting) == 0 {
			one.retired = true
			delete(manager.pools, id)
			unused = append(unused, one)
		}
	}
	manager.mutex.Unlock()
	for _, one := range unused {
		manager.removeCode(one)
	}
}

// take gives a process that no other call uses: an idle one, a new one, or the next to be free.
func (manager *Manager) take(ctx context.Context, one *pool) (box *process, cold bool, err error) {
	defer func() {
		<-one.waiting
		if err != nil {
			manager.removeCode(one)
		}
	}()
	timeout := time.NewTimer(manager.settings.Wait)
	defer timeout.Stop()
	patient := false
	for {
		// An idle process first: select would choose at random.
		select {
		case box := <-one.idle:
			if box.wakes() {
				return box, false, nil
			}
			manager.discard(one, box)
			continue
		default:
		}
		if one.ending.Load() > 0 && !patient {
			// Most calls leave nothing for later: their process is back long before another starts.
			patient = true
			select {
			case box := <-one.idle:
				one.idle <- box
			case <-time.After(endingDelay):
			}
			continue
		}
		select {
		case box := <-one.idle:
			if box.wakes() {
				return box, false, nil
			}
			manager.discard(one, box)
		case one.slots <- struct{}{}:
			box, err := manager.open(ctx, one, timeout.C)
			if err != nil {
				<-one.slots
				return nil, true, err
			}
			return box, true, nil
		case <-timeout.C:
			return nil, false, ErrBusy
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

// open gives a new process of a version: a spare that becomes one, or else one that starts now.
func (manager *Manager) open(ctx context.Context, one *pool, timeout <-chan time.Time) (*process, error) {
	// A client that leaves does not cancel the start: the next call uses the process.
	starting := context.WithoutCancel(ctx)
	if err := manager.prepare(starting, one); err != nil {
		return nil, err
	}
	if manager.fitsSpare(one.target.Settings, one.values) {
		box, err := manager.takeSpare(ctx, timeout)
		if err != nil {
			return nil, err
		}
		if box != nil {
			if err := box.adopt(starting, one.code, one.values); err != nil {
				manager.drop(box)
				return nil, err
			}
			manager.mutex.Lock()
			manager.counts.Adopted++
			manager.mutex.Unlock()
			return box, nil
		}
	}
	if err := manager.reserve(ctx, timeout); err != nil {
		return nil, err
	}
	box, err := manager.launch(starting, one.target, one.code, one.values)
	if err != nil {
		<-manager.total
		return nil, err
	}
	return box, nil
}

// prepare reads the code and the environment of a version, once for all its processes.
func (manager *Manager) prepare(ctx context.Context, one *pool) error {
	one.codeOnce.Do(func() {
		var code Code
		if code, one.values, one.codeErr = manager.load(ctx, one.target); one.codeErr == nil {
			one.code = one.folder
			one.codeErr = writeCode(one.code, code)
		}
	})
	if one.codeErr != nil {
		// Not kept: the database or the key may be back for the next call.
		err := one.codeErr
		manager.mutex.Lock()
		if manager.pools[one.target.key()] == one {
			delete(manager.pools, one.target.key())
			one.retired = true
		}
		manager.mutex.Unlock()
		return fmt.Errorf("%w: load %s: %w", ErrUnavailable, one.target.Function, err)
	}
	return nil
}

// launch starts a process in a place that the caller holds, and counts it.
func (manager *Manager) launch(ctx context.Context, target Target, code string, environment map[string]string) (*process, error) {
	box, err := manager.start(ctx, target, code, environment)
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	if err != nil {
		manager.counts.Failed++
		return nil, err
	}
	manager.counts.Started++
	manager.live[box] = struct{}{}
	return box, nil
}

// reserve takes one of the places that all functions share, from an idle process if needed.
func (manager *Manager) reserve(ctx context.Context, timeout <-chan time.Time) error {
	retry := time.NewTicker(20 * time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case manager.total <- struct{}{}:
			return nil
		default:
		}
		// A spare first, even one about to be ready: no function loses its process for it.
		if manager.evictSpare() || !manager.spareSoon() && manager.evict() {
			continue
		}
		select {
		case manager.total <- struct{}{}:
			return nil
		case <-retry.C:
		case <-timeout:
			return ErrUnavailable
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// evict stops an idle process of any function, so that one function cannot keep every place.
func (manager *Manager) evict() bool {
	for _, one := range manager.every() {
		select {
		case box := <-one.idle:
			manager.discard(one, box)
			return true
		default:
		}
	}
	return false
}

func (manager *Manager) every() []*pool {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	every := make([]*pool, 0, len(manager.pools))
	for _, one := range manager.pools {
		every = append(every, one)
	}
	return every
}

func (manager *Manager) discard(one *pool, box *process) {
	manager.drop(box)
	<-one.slots
	manager.removeCode(one)
}

// drop stops a process and gives its place back.
func (manager *Manager) drop(box *process) {
	if err := box.stop(); err != nil {
		manager.logger.Error("a process did not stop cleanly", "process", box.id, "error", err)
	}
	manager.mutex.Lock()
	delete(manager.live, box)
	manager.counts.Discarded++
	manager.mutex.Unlock()
	<-manager.total
}

// giveBack lets the next call use the process, unless it has served enough.
func (manager *Manager) giveBack(one *pool, box *process) {
	limit := int64(one.target.Settings.MemoryMiB) << 20
	manager.mutex.Lock()
	leaving := one.retired || manager.closed || time.Since(box.startedAt) > manager.settings.Age || box.group.number("memory.current") > limit*8/10
	if !leaving {
		box.idleSince = time.Now()
		box.rest.sleep(restDelay, box.group.freeze)
		one.idle <- box // Never blocks: there are as many places as processes.
	}
	manager.mutex.Unlock()
	if leaving {
		manager.discard(one, box)
	}
}

// Sweep stops the processes that were not used for a while, until ctx ends.
func (manager *Manager) Sweep(ctx context.Context) {
	ticker := time.NewTicker(max(time.Second, manager.settings.Idle/20))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for _, one := range manager.every() {
			for range len(one.idle) {
				select {
				case box := <-one.idle:
					if time.Since(box.idleSince) >= manager.settings.Idle || !box.alive() {
						manager.discard(one, box)
					} else {
						one.idle <- box
					}
				default:
				}
			}
		}
		manager.forget()
	}
}

// Try starts one process of a version that is not active yet, and stops it: a version that does
// not start is never activated.
func (manager *Manager) Try(ctx context.Context, target Target, code Code, values map[string]string) error {
	timeout := time.NewTimer(manager.settings.Wait)
	defer timeout.Stop()
	if err := manager.reserve(ctx, timeout.C); err != nil {
		return err
	}
	defer func() { <-manager.total }()
	folder := filepath.Join(folderRoot, "try-"+strconv.FormatInt(started.Add(1), 10))
	defer func() { _ = os.RemoveAll(folder) }()
	if err := writeCode(folder, code); err != nil {
		return err
	}
	box, err := manager.start(ctx, target, folder, values)
	if err != nil {
		return err
	}
	return box.stop()
}

// Counts tells how many processes there are and were.
func (manager *Manager) Counts() Counts {
	manager.mutex.Lock()
	counts := manager.counts
	counts.Live, counts.Maximum = len(manager.live), manager.settings.Processes
	idle := 0
	for _, one := range manager.pools {
		counts.Waiting += len(one.waiting)
		idle += len(one.idle)
	}
	for _, one := range manager.spares {
		if one.isReady() {
			counts.Spare++
		}
	}
	counts.Busy = max(0, counts.Live-idle-counts.Spare)
	live := slices.Collect(maps.Keys(manager.live))
	manager.mutex.Unlock()
	// Read without the lock, which calls need. A process that stopped meanwhile counts for nothing.
	for _, box := range live {
		counts.Memory += box.group.number("memory.current")
	}
	return counts
}

// Close waits for the calls under way until ctx ends, then stops every process.
func (manager *Manager) Close(ctx context.Context) {
	manager.mutex.Lock()
	manager.closed = true
	manager.mutex.Unlock()
	done := make(chan struct{})
	go func() {
		manager.calls.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	for box := range manager.live {
		if err := box.group.remove(); err != nil {
			manager.logger.Error("a process did not stop cleanly", "process", box.id, "error", err)
		}
	}
}
