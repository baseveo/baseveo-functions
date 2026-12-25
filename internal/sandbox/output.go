package sandbox

import (
	"bytes"
	"strings"
	"sync"
	"time"
)

const (
	// maximumOutput is what one call may write; the rest is cut and counted.
	maximumOutput = 256 << 10
	// outputDelay is how long the last lines of a call may take to leave the sandbox.
	outputDelay = 200 * time.Millisecond
)

// endMark is what the platform's code writes when a call ends. A function can write it too: it
// would only cut its own logs.
var endMark = []byte("\x00\n")

// output keeps what a process writes during one call. Neither its content nor its size is trusted.
type output struct {
	mutex  sync.Mutex
	kept   []byte
	cut    bool
	marked chan struct{}
}

func (output *output) Write(content []byte) (int, error) {
	output.mutex.Lock()
	defer output.mutex.Unlock()
	room := maximumOutput + len(endMark) - len(output.kept)
	if len(content) > room {
		output.cut = true
	}
	output.kept = append(output.kept, content[:max(0, min(room, len(content)))]...)
	// Looked for in what just came too: the mark must be seen also when the output was cut.
	if output.marked != nil && (bytes.HasSuffix(output.kept, endMark) || bytes.HasSuffix(content, endMark)) {
		close(output.marked)
		output.marked = nil
	}
	return len(content), nil
}

// expectEnd returns a channel that closes when the end of the call is written.
func (output *output) expectEnd() <-chan struct{} {
	output.mutex.Lock()
	defer output.mutex.Unlock()
	marked := make(chan struct{})
	output.marked = marked
	return marked
}

// take gives what the call wrote, and starts again for the next one.
func (output *output) take() string {
	output.mutex.Lock()
	defer output.mutex.Unlock()
	kept := strings.ToValidUTF8(string(bytes.TrimSuffix(output.kept, endMark)), "\uFFFD")
	// PostgreSQL text holds no NUL.
	kept = strings.TrimSpace(strings.ReplaceAll(kept, "\x00", ""))
	if output.cut {
		kept += "\n[the rest of the output was cut]"
	}
	output.kept, output.cut, output.marked = nil, false, nil
	return kept
}
