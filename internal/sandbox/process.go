// Package sandbox runs functions, each process in a gVisor sandbox of its own that has no network,
// no right on the host and limits it cannot change.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/baseveo/baseveo-functions/internal/egress"
	"github.com/baseveo/baseveo-functions/internal/functions"
)

const (
	// startTimeout bounds the start of a process, the loading of the function included.
	startTimeout = 15 * time.Second
	// folderRoot is a tmpfs: the sockets, and the code and secrets of the functions that run.
	folderRoot = "/run/calls"
)

// Code is what a version runs.
type Code struct {
	Bundle []byte
	// TypeScript tells that Bundle is a source without imports, not the output of the bundler.
	TypeScript bool
	// Assets are the files the function reads next to its code, by path under assets/.
	Assets map[string][]byte
}

// StartError is a function that does not start: its own output says why.
type StartError struct {
	Output string
	cause  error
}

// NewStartError returns the error of a function that stopped while it started.
func NewStartError(output string) *StartError {
	return &StartError{Output: output, cause: errors.New("the function stopped while it started")}
}

func (start *StartError) Error() string { return start.cause.Error() }
func (start *StartError) Unwrap() error { return start.cause }

type process struct {
	id        string
	folder    string
	group     cgroup
	client    *http.Client
	listeners []net.Listener
	entrance  *entrance
	exited    chan struct{}
	output    *output
	// depth is the number of the current call in a chain of functions.
	depth     atomic.Int64
	startedAt time.Time
	idleSince time.Time
	rest      rest
}

var started atomic.Int64

// writeCode puts the files of a version where its processes mount them, read-only.
func writeCode(folder string, code Code) error {
	file, main := "index.js", ""
	if code.TypeScript {
		file = "index.ts"
	}
	main = "import * as all from \"./" + file + "\";\nexport default all.default;\n"
	contents := map[string][]byte{file: code.Bundle, "main.js": []byte(main)}
	for name, content := range code.Assets {
		// Checked when it was uploaded, and again here, where a bad name would write elsewhere.
		if !filepath.IsLocal(name) {
			return fmt.Errorf("asset %q is not a local path", name)
		}
		contents[filepath.Join("assets", name)] = content
	}
	for name, content := range contents {
		path := filepath.Join(folder, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (manager *Manager) start(ctx context.Context, target Target, code string, environment map[string]string) (_ *process, err error) {
	id := target.Function + "-" + strconv.FormatInt(started.Add(1), 10)
	box := &process{id: id, folder: filepath.Join(folderRoot, id), exited: make(chan struct{}), output: &output{}, startedAt: time.Now()}
	calls, bundle := box.folder+"/call", box.folder+"/bundle"
	running := false
	defer func() {
		if err != nil {
			if !running {
				close(box.exited)
			}
			err = errors.Join(err, box.stop())
		}
	}()
	folders := []string{box.folder, calls, bundle}
	if code == "" {
		// A spare has a folder of its own, which its function will fill.
		code = box.folder + "/function"
		folders = append(folders, code)
	}
	for _, folder := range folders {
		if err := os.Mkdir(folder, 0o700); err != nil {
			return nil, err
		}
	}
	if box.group, err = newCgroup(id, int64(target.Settings.MemoryMiB)<<20); err != nil {
		return nil, err
	}

	listen := func(file string) (net.Listener, error) {
		listener, err := net.Listen("unix", filepath.Join(calls, file)) //nolint:noctx // Closed with the process.
		if err == nil {
			box.listeners = append(box.listeners, listener)
		}
		return listener, err
	}
	proxy := egress.New(manager.settings.Egress, func() int { return int(box.depth.Load()) })
	web, err := listen("http.sock")
	if err != nil {
		return nil, err
	}
	go func() { _ = (&http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}).Serve(web) }()

	entry, err := listen(entranceSocket)
	if err != nil {
		return nil, err
	}
	box.entrance = newEntrance()
	go box.entrance.open(entry, box.exited)

	hosts, addresses := localAddresses(target.Settings.TCP)
	for i, destination := range target.Settings.TCP {
		listener, err := listen(tcpSocket(i))
		if err != nil {
			return nil, err
		}
		go proxy.Forward(listener, destination)
	}
	if err := os.WriteFile(box.folder+"/hosts", []byte(hosts), 0o600); err != nil {
		return nil, err
	}
	specification, err := specification(box.folder, code, target.Settings, addresses, environment)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(bundle+"/config.json", specification, 0o600); err != nil {
		return nil, err
	}

	command := exec.Command("/gvisor/runsc", "--root", box.folder+"/state", "--rootless", "--ignore-cgroups", //nolint:gosec,noctx // id is a valid name and a number; stop ends it.
		"--platform=systrap", "--network=none", "--host-uds=open", "run", "--bundle", bundle, id)
	// Nothing of the service's own environment goes further.
	command.Env = []string{"PATH=/usr/bin:/bin", "TMPDIR=/tmp"}
	command.Stdout, command.Stderr = box.output, box.output
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	closeGroup, err := box.group.attach(command.SysProcAttr)
	if err != nil {
		return nil, err
	}
	defer closeGroup()
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start gVisor: %w", err)
	}
	running = true
	go func() {
		_ = command.Wait()
		close(box.exited)
	}()

	box.client = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return box.entrance.next(ctx, box.exited)
			},
			MaxIdleConns: 1, DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	select {
	case <-box.entrance.ready:
		// The secrets of the function were in it.
		if err := os.Remove(bundle + "/config.json"); err != nil {
			return nil, err
		}
		return box, nil
	case <-box.exited:
		return nil, NewStartError(box.output.take())
	case <-ctx.Done():
		return nil, &StartError{Output: box.output.take(), cause: fmt.Errorf("the function did not start in time: %w", ctx.Err())}
	}
}

// localAddresses gives each declared host a local address in the /etc/hosts of the sandbox, so
// that the function keeps using its name, and TLS its certificate.
func localAddresses(destinations []string) (hosts string, addresses []string) {
	hosts = "127.0.0.1 localhost\n"
	known := map[string]string{}
	for _, destination := range destinations {
		host, port, _ := net.SplitHostPort(destination)
		host = strings.ToLower(host)
		if known[host] == "" {
			known[host] = "127.0.1." + strconv.Itoa(len(known)+1)
			hosts += known[host] + " " + host + "\n"
		}
		addresses = append(addresses, net.JoinHostPort(known[host], port))
	}
	return hosts, addresses
}

func specification(folder, code string, settings functions.Settings, addresses []string, environment map[string]string) ([]byte, error) {
	variables := map[string]string{
		"PATH": "/bin", "HOME": "/tmp", "DENO_DIR": "/tmp/deno", "DENO_NO_UPDATE_CHECK": "1", "NO_COLOR": "1",
		"DENO_CERT": "/etc/ca-certificates.crt", "HTTP_PROXY": "http://127.0.0.1:3128", "HTTPS_PROXY": "http://127.0.0.1:3128",
		// The proxy says who calls and how deep: a function that skipped it would only lose access.
		"NO_PROXY": "localhost,127.0.0.1",
	}
	maps.Copy(variables, environment)
	list := make([]string, 0, len(variables))
	for name, value := range variables {
		list = append(list, name+"="+value)
	}
	slices.Sort(list)

	arguments := append([]string{"/platform/functions", "inside", strconv.Itoa(len(addresses))}, addresses...)
	arguments = append(arguments, "/bin/deno", "run", "--no-prompt", "--no-config", "--no-lock", "--no-remote", "--no-npm", "--unstable-no-legacy-abort",
		// Garbage collection starts before the host's limit ends the process.
		"--v8-flags=--max-old-space-size="+strconv.Itoa(settings.MemoryMiB*5/8),
	)
	arguments = append(arguments, permissions()...)
	arguments = append(arguments, "/platform/"+settings.Context+".js")

	bind := func(destination, source, mode string) map[string]any {
		return map[string]any{"destination": destination, "type": "bind", "source": source, "options": []string{"bind", mode, "nosuid", "nodev"}}
	}
	namespaces := []map[string]string{}
	for _, kind := range []string{"pid", "network", "ipc", "uts", "mount"} {
		namespaces = append(namespaces, map[string]string{"type": kind})
	}
	return json.Marshal(map[string]any{
		"ociVersion": "1.0.0",
		"hostname":   "function",
		"root":       map[string]any{"path": "/rootfs", "readonly": true},
		"process": map[string]any{
			"user": map[string]int{"uid": 0, "gid": 0}, "cwd": "/function", "args": arguments, "env": list,
			"capabilities": map[string]any{}, "noNewPrivileges": true,
			"rlimits": []map[string]any{{"type": "RLIMIT_NOFILE", "hard": 1024, "soft": 1024}},
		},
		"mounts": []map[string]any{
			{"destination": "/proc", "type": "proc", "source": "proc"},
			{"destination": "/tmp", "type": "tmpfs", "source": "tmpfs", "options": []string{"size=32m", "mode=1777", "nosuid", "nodev"}},
			// Its own memory, for the one socket Deno opens.
			{"destination": "/run/call", "type": "tmpfs", "source": "tmpfs", "options": []string{"size=64k", "mode=0700", "nosuid", "nodev"}},
			// Nothing of the host can be written: all functions share its memory of files, and what one
			// put there, the service would follow.
			bind("/function", code, "ro"), bind("/etc/hosts", folder+"/hosts", "ro"), bind(hostSockets, folder+"/call", "ro"),
		},
		"linux": map[string]any{"namespaces": namespaces},
	})
}

func (box *process) alive() bool {
	select {
	case <-box.exited:
		return false
	default:
		return true
	}
}

// wakes makes an idle process run again, and tells whether it can serve.
func (box *process) wakes() bool {
	return box.alive() && box.rest.wake(box.group.freeze) == nil
}

func (box *process) stop() error {
	for _, listener := range box.listeners {
		_ = listener.Close()
	}
	if box.client != nil {
		box.client.CloseIdleConnections()
	}
	var err error
	if box.group.path != "" {
		err = box.group.remove()
	}
	<-box.exited
	return errors.Join(err, os.RemoveAll(box.folder))
}
