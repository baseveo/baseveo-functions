package sandbox

import (
	"bufio"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"

	"github.com/baseveo/baseveo-functions/internal/egress"
)

const (
	// hostSockets is where a sandbox sees the sockets of the service, read-only.
	hostSockets = "/run/host"
	// callSocket is where Deno listens, in the memory of the sandbox: sandbox/platform.js.
	callSocket = "/run/call/in.sock"
)

// Inside is the first process of a sandbox. The sandbox has a loopback and nothing else: this
// joins the addresses that a library expects to the sockets of the service, then starts Deno and
// brings it the calls.
//
// Arguments: the number of declared TCP destinations, their local addresses, then the command.
func Inside(arguments []string) error {
	if len(arguments) < 2 {
		return errors.New("bad arguments")
	}
	count, err := strconv.Atoi(arguments[0])
	if err != nil || count < 0 || len(arguments) < count+2 {
		return errors.New("bad arguments")
	}
	if err := relay("127.0.0.1:3128", hostSockets+"/http.sock"); err != nil {
		return err
	}
	for i, address := range arguments[1 : count+1] {
		if err := relay(address, hostSockets+"/"+tcpSocket(i)); err != nil {
			return err
		}
	}
	command := exec.Command(arguments[count+1], arguments[count+2:]...) //nolint:gosec,noctx // The service wrote these arguments; the sandbox ends with the command.
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Start(); err != nil {
		return err
	}
	go bringCalls(hostSockets+"/"+entranceSocket, callSocket)
	return command.Wait()
}

func tcpSocket(i int) string { return "tcp-" + strconv.Itoa(i) + ".sock" }

func relay(address, socket string) error {
	listener, err := net.Listen("tcp", address) //nolint:noctx // Lives as long as the sandbox.
	if err != nil {
		return err
	}
	go func() {
		for {
			local, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = local.Close() }()
				outside, err := net.Dial("unix", socket) //nolint:noctx // A local socket answers at once.
				if err != nil {
					return
				}
				defer func() { _ = outside.Close() }()
				egress.Join(local, bufio.NewReader(local), outside)
			}()
		}
	}()
	return nil
}
