package sandbox

import (
	"sync"
	"time"
)

// restDelay is how long after a call its process still runs. Calls that follow each other never
// wait for it to wake up.
const restDelay = time.Second

// rest freezes a process that serves no call. A function that left a timer or a loop behind would
// otherwise use a core that no limit counts, until its process is stopped.
type rest struct {
	mutex sync.Mutex
	timer *time.Timer
	// idle tells that no call uses the process.
	idle, frozen bool
}

// sleep freezes the process with freeze after delay, unless wake comes first.
func (rest *rest) sleep(delay time.Duration, freeze func(bool) error) {
	rest.mutex.Lock()
	defer rest.mutex.Unlock()
	rest.idle = true
	rest.timer = time.AfterFunc(delay, func() {
		rest.mutex.Lock()
		defer rest.mutex.Unlock()
		if rest.idle && !rest.frozen {
			// One that is being stopped has no cgroup any more, and needs none of this.
			rest.frozen = freeze(true) == nil
		}
	})
}

// wake lets the process run again.
func (rest *rest) wake(freeze func(bool) error) error {
	rest.mutex.Lock()
	defer rest.mutex.Unlock()
	rest.idle = false
	if rest.timer != nil {
		rest.timer.Stop()
	}
	if !rest.frozen {
		return nil
	}
	if err := freeze(false); err != nil {
		return err
	}
	rest.frozen = false
	return nil
}
