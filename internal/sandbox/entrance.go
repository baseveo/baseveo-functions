package sandbox

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"time"

	"github.com/baseveo/baseveo-functions/internal/egress"
)

// entranceSocket is the socket of the service from which a sandbox fetches its calls.
const entranceSocket = "in.sock"

// An entrance is how calls reach a sandbox. The service listens and the sandbox comes for them, so
// that the service never opens a path that a sandbox could have changed.
type entrance struct {
	// ready is closed by the first connection: the function is loaded.
	ready       chan struct{}
	connections chan net.Conn
}

func newEntrance() *entrance {
	return &entrance{ready: make(chan struct{}), connections: make(chan net.Conn)}
}

// open takes one connection at a time, until listener closes or the process exits. The others wait
// in the kernel, which bounds them.
func (entrance *entrance) open(listener net.Listener, exited <-chan struct{}) {
	for first := true; ; first = false {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		if first {
			close(entrance.ready)
		}
		select {
		case entrance.connections <- connection:
		case <-exited:
			_ = connection.Close()
			return
		}
	}
}

// next gives a connection to the function.
func (entrance *entrance) next(ctx context.Context, exited <-chan struct{}) (net.Conn, error) {
	select {
	case connection := <-entrance.connections:
		return connection, nil
	case <-exited:
		return nil, errors.New("the process stopped")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// copySize is large: each read and write of a sandbox costs more than the copy itself.
const copySize = 256 << 10

// largeWrites is a connection that io.Copy fills by copySize.
type largeWrites struct{ *net.UnixConn }

func (connection largeWrites) ReadFrom(source io.Reader) (int64, error) {
	return io.CopyBuffer(struct{ io.Writer }{connection.UnixConn}, struct{ io.Reader }{source}, make([]byte, copySize))
}

func (connection largeWrites) WriteTo(target io.Writer) (int64, error) {
	return io.CopyBuffer(struct{ io.Writer }{target}, struct{ io.Reader }{connection.UnixConn}, make([]byte, copySize))
}

// bringCalls runs in the sandbox. It keeps one connection to the entrance waiting, and joins it to
// the function when the service writes in it.
func bringCalls(entrance, function string) {
	for {
		if connection, err := net.Dial("unix", function); err == nil { //nolint:noctx // A local socket answers at once.
			_ = connection.Close()
			break
		}
		time.Sleep(time.Millisecond)
	}
	for {
		service, err := net.Dial("unix", entrance) //nolint:noctx // As above.
		if err != nil {
			return // The service is stopping this sandbox.
		}
		call := bufio.NewReaderSize(service, copySize)
		if _, err := call.Peek(1); err != nil {
			_ = service.Close()
			time.Sleep(time.Millisecond)
			continue
		}
		go func() {
			defer func() { _ = service.Close() }()
			inside, err := net.Dial("unix", function) //nolint:noctx // As above.
			if err != nil {
				return
			}
			defer func() { _ = inside.Close() }()
			egress.Join(largeWrites{service.(*net.UnixConn)}, call, largeWrites{inside.(*net.UnixConn)})
		}()
	}
}
