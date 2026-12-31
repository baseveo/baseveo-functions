package sandbox

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listenAt(t *testing.T, path string) net.Listener {
	t.Helper()
	listener, err := net.Listen("unix", path) //nolint:noctx // Closed with the test.
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestCallsReachTheFunctionThroughTheConnectionsOfItsSandbox(t *testing.T) {
	folder := t.TempDir()
	service, function := filepath.Join(folder, "service.sock"), filepath.Join(folder, "function.sock")
	exited := make(chan struct{})
	entrance := newEntrance()
	calls := listenAt(t, service)
	go entrance.open(calls, exited)
	go bringCalls(service, function)
	select {
	case <-entrance.ready:
		t.Fatal("the function does not listen yet")
	case <-time.After(20 * time.Millisecond):
	}
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { //nolint:gosec // G112: a test.
		_, _ = io.Copy(writer, request.Body)
	})}
	loaded := listenAt(t, function)
	go func() { _ = server.Serve(loaded) }()
	t.Cleanup(func() { _ = server.Close() })
	<-entrance.ready

	client := &http.Client{Transport: &http.Transport{MaxIdleConns: 1, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return entrance.next(ctx, exited) }}}
	body := strings.Repeat("a long body ", 100_000)
	for range 3 {
		response, err := client.Post("http://function/", "text/plain", strings.NewReader(body)) //nolint:noctx // A test.
		require.NoError(t, err)
		content, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		assert.Equal(t, body, string(content))
		require.NoError(t, response.Body.Close())
		client.CloseIdleConnections()
	}
	close(exited)
	client.CloseIdleConnections()
	require.Eventually(t, func() bool {
		_, err := entrance.next(t.Context(), exited)
		return err != nil
	}, time.Second, time.Millisecond, "a process that stopped gives no connection")
}

func TestAProcessSleepsBetweenCallsOnly(t *testing.T) {
	var rest rest
	frozen := make(chan bool, 10)
	freeze := func(value bool) error {
		frozen <- value
		return nil
	}
	rest.sleep(time.Hour, freeze)
	require.NoError(t, rest.wake(freeze))
	assert.Empty(t, frozen, "the next call came before it slept")

	rest.sleep(0, freeze)
	assert.True(t, <-frozen)
	require.NoError(t, rest.wake(freeze))
	assert.False(t, <-frozen)
	require.NoError(t, rest.wake(freeze))
	assert.Empty(t, frozen, "it runs already")

	rest.sleep(0, freeze)
	<-frozen
	require.Error(t, rest.wake(func(bool) error { return io.ErrUnexpectedEOF }), "a process that stays frozen serves nothing")
}
