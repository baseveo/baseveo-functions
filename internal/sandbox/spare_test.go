package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/functions"
)

func TestASpareIsForAVersionThatAsksForNothingSpecial(t *testing.T) {
	manager := New(Settings{Processes: 2, Spares: 1, SpareMemoryMiB: 256}, nil, slog.New(slog.DiscardHandler))
	usual := functions.Settings{Context: functions.ContextProcess, MemoryMiB: 256}
	assert.True(t, manager.fitsSpare(usual, map[string]string{"STRIPE_KEY": "x", "NODE_ENV": "production", "BASEVEO_URL": "x"}))
	for name, change := range map[string]func(*functions.Settings){
		"memory":  func(settings *functions.Settings) { settings.MemoryMiB = 512 },
		"tcp":     func(settings *functions.Settings) { settings.TCP = []string{"db.example.com:5432"} },
		"context": func(settings *functions.Settings) { settings.Context = functions.ContextRequest },
	} {
		other := usual
		change(&other)
		assert.False(t, manager.fitsSpare(other, nil), name)
	}
	for _, name := range []string{"TZ", "NODE_OPTIONS", "HTTPS_PROXY", "no_proxy", "LC_ALL", "SSL_CERT_FILE"} {
		assert.False(t, manager.fitsSpare(usual, map[string]string{name: "x"}), name)
	}
	manager.settings.Spares = 0
	assert.False(t, manager.fitsSpare(usual, nil))
}

func TestACallThatNeedsAPlaceWaitsForAStartUnderWay(t *testing.T) {
	manager := New(Settings{Processes: 2, Spares: 2}, nil, slog.New(slog.DiscardHandler))
	take := func() string {
		box, err := manager.takeSpare(t.Context(), nil)
		require.NoError(t, err)
		if box == nil {
			return ""
		}
		return box.id
	}
	starting, ready := &spare{ready: make(chan struct{})}, &spare{ready: make(chan struct{}), box: &process{id: "ready", exited: make(chan struct{})}}
	close(ready.ready)
	manager.spares = []*spare{starting, ready}
	assert.Equal(t, 1, manager.Counts().Spare)
	assert.Equal(t, "ready", take(), "one that is ready comes first")

	over := make(chan time.Time, 1)
	over <- time.Now()
	_, err := manager.takeSpare(t.Context(), over)
	require.ErrorIs(t, err, ErrUnavailable, "a start that hangs holds no call longer than it may wait")
	left, leave := context.WithCancel(t.Context())
	leave()
	_, err = manager.takeSpare(left, nil)
	require.ErrorIs(t, err, context.Canceled)

	starting.box = &process{id: "started", exited: make(chan struct{})}
	close(starting.ready)
	assert.Equal(t, "started", take(), "it stays for the next call")
	assert.Empty(t, take(), "each is given once")

	failed := &spare{ready: make(chan struct{})}
	close(failed.ready)
	manager.spares = []*spare{failed}
	assert.Empty(t, take(), "a start that failed leaves the call to start its own")
	manager.putBack(failed)
	assert.Empty(t, manager.spares)
}

func TestASpareIsNeverGivenTwice(t *testing.T) {
	manager := New(Settings{Processes: 100, Spares: 100}, nil, slog.New(slog.DiscardHandler))
	for range 100 {
		one := &spare{ready: make(chan struct{}), box: &process{exited: make(chan struct{})}}
		manager.spares = append(manager.spares, one)
		time.AfterFunc(time.Millisecond, func() { close(one.ready) })
	}
	given := make(chan *process, 400)
	var calls sync.WaitGroup
	for range 400 {
		calls.Go(func() {
			box, _ := manager.takeSpare(t.Context(), nil)
			given <- box
		})
	}
	calls.Wait()
	close(given)
	seen := map[*process]bool{}
	for box := range given {
		assert.False(t, box != nil && seen[box])
		seen[box] = true
	}
	delete(seen, nil)
	assert.Len(t, seen, 100)
}

// standIn answers on a socket as sandbox/spare.js does.
func standIn(t *testing.T, answer http.HandlerFunc) *process {
	t.Helper()
	folder := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(folder, "function"), 0o700))
	listener, err := net.Listen("unix", filepath.Join(folder, "in.sock")) //nolint:noctx // Closed with the test.
	require.NoError(t, err)
	server := &http.Server{Handler: answer} //nolint:gosec // G112: a test.
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", listener.Addr().String())
	}
	return &process{folder: folder, output: &output{}, exited: make(chan struct{}), client: &http.Client{Transport: &http.Transport{DialContext: dial}}}
}

func TestASpareGetsTheCodeThenTheEnvironment(t *testing.T) {
	code := filepath.Join(t.TempDir(), "code")
	require.NoError(t, writeCode(code, Code{Bundle: []byte("a"), Assets: map[string][]byte{"mail/hello.html": []byte("b")}}))
	var folder string
	box := standIn(t, func(_ http.ResponseWriter, request *http.Request) {
		var environment map[string]string
		assert.Equal(t, "start", request.Header.Get("Baseveo-Control"))
		assert.NoError(t, json.NewDecoder(request.Body).Decode(&environment))
		assert.Equal(t, map[string]string{"KEY": "value"}, environment)
		content, err := os.ReadFile(filepath.Join(folder, "function/assets/mail/hello.html")) //nolint:gosec // G304: a temporary folder.
		assert.NoError(t, err)
		assert.Equal(t, "b", string(content))
	})
	folder = box.folder
	require.NoError(t, box.adopt(t.Context(), code, map[string]string{"KEY": "value"}))
	assert.False(t, box.startedAt.IsZero())
}

func TestAFunctionThatStopsWhileASpareLoadsItSaysWhy(t *testing.T) {
	code := filepath.Join(t.TempDir(), "code")
	require.NoError(t, writeCode(code, Code{Bundle: []byte("a")}))
	var box *process
	box = standIn(t, func(http.ResponseWriter, *http.Request) {
		_, _ = io.WriteString(box.output, "Error: broken")
		close(box.exited)
		panic(http.ErrAbortHandler)
	})
	var start *StartError
	require.ErrorAs(t, box.adopt(t.Context(), code, nil), &start)
	assert.Equal(t, "Error: broken", start.Output)
}

func TestAStartUnderWayCostsNoFunctionItsProcess(t *testing.T) {
	manager := New(Settings{Processes: 1, Spares: 1}, nil, slog.New(slog.DiscardHandler))
	manager.spares = []*spare{{begun: time.Now(), ready: make(chan struct{})}}
	assert.True(t, manager.spareSoon())
	assert.False(t, manager.evictSpare(), "nothing to stop yet")
	manager.spares[0].begun = time.Now().Add(-2 * spareStart)
	assert.False(t, manager.spareSoon(), "a start that hangs blocks no call")
}
