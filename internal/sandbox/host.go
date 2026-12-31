package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cgroupRoot = "/sys/fs/cgroup"

// userID is the user that serves, never root.
const userID = 65532

// DelegateCgroup gives the cgroup of this container to the user that serves, so that it can limit
// each sandbox without being root.
func DelegateCgroup() error {
	controllers, err := os.ReadFile(cgroupRoot + "/cgroup.controllers")
	if err != nil {
		return errors.New("cgroups v2 are needed to limit memory and CPU")
	}
	for _, name := range []string{"cpu", "memory", "pids"} {
		if !strings.Contains(" "+strings.TrimSpace(string(controllers))+" ", " "+name+" ") {
			return fmt.Errorf("the cgroup controller %s is not available", name)
		}
	}
	service, sandboxes := cgroupRoot+"/service", cgroupRoot+"/sandboxes"
	for _, folder := range []string{service, sandboxes} {
		if err := os.Mkdir(folder, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("the cgroup is read-only (security_opt writable-cgroups=true, Docker 28.4 or later): %w", err)
		}
	}
	// A cgroup with processes of its own cannot limit its children.
	processes, err := os.ReadFile(cgroupRoot + "/cgroup.procs")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(string(processes)) {
		if err := os.WriteFile(service+"/cgroup.procs", []byte(id), 0); err != nil && !errors.Is(err, syscall.ESRCH) { //nolint:gosec // G703: both are constants.
			return fmt.Errorf("move process %s: %w", id, err)
		}
	}
	for _, folder := range []string{cgroupRoot, sandboxes} {
		if err := os.WriteFile(folder+"/cgroup.subtree_control", []byte("+cpu +memory +pids"), 0); err != nil {
			return fmt.Errorf("enable the controllers of %s: %w", folder, err)
		}
	}
	// The folder comes last: root holds no right to enter the folder of another user here.
	for _, path := range []string{cgroupRoot + "/cgroup.procs", sandboxes + "/cgroup.procs", sandboxes + "/cgroup.subtree_control", sandboxes} {
		if err := os.Chown(path, userID, userID); err != nil {
			return err
		}
	}
	return nil
}

// DropRoot becomes the user that serves and starts command again as that user, for good.
func DropRoot(command []string) error {
	if err := syscall.Setgroups([]int{userID}); err != nil {
		return err
	}
	if err := syscall.Setgid(userID); err != nil {
		return err
	}
	if err := syscall.Setuid(userID); err != nil {
		return err
	}
	// tini passes signals on and collects what sandboxes leave: it must be this user too.
	return syscall.Exec("/usr/bin/tini", append([]string{"tini", "-g", "--"}, command...), os.Environ()) //nolint:gosec // G204: the program gives its own name.
}

// CheckPrivileges refuses to serve with a right that the design says it does not need.
func CheckPrivileges() error {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(status)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), ":\t")
		switch name {
		case "CapInh", "CapPrm", "CapEff", "CapAmb":
			if strings.Trim(value, "0") != "" {
				return fmt.Errorf("the service still has capabilities: %s", line)
			}
		case "NoNewPrivs":
			if value != "1" {
				return errors.New("security_opt no-new-privileges is needed")
			}
		}
	}
	return nil
}

// cgroup limits one sandbox. gVisor's own processes count too.
type cgroup struct{ path string }

func newCgroup(name string, memory int64) (cgroup, error) {
	group := cgroup{filepath.Join(cgroupRoot, "sandboxes", name)}
	if err := os.Mkdir(group.path, 0o750); err != nil {
		return group, err
	}
	for file, value := range map[string]string{
		"memory.max":       strconv.FormatInt(memory, 10),
		"memory.swap.max":  "0",
		"memory.oom.group": "1",
		"cpu.max":          "100000 100000",
		"pids.max":         "256",
	} {
		// A host without swap accounting has no memory.swap.max, and nothing to limit.
		if err := os.WriteFile(filepath.Join(group.path, file), []byte(value), 0); err != nil && (file != "memory.swap.max" || !errors.Is(err, os.ErrNotExist)) {
			return group, fmt.Errorf("limit %s: %w", file, err)
		}
	}
	return group, nil
}

// attach makes the next process start in the cgroup, so that nothing of it runs without limits.
func (group cgroup) attach(attributes *syscall.SysProcAttr) (done func(), err error) {
	folder, err := os.Open(group.path)
	if err != nil {
		return nil, err
	}
	attributes.UseCgroupFD, attributes.CgroupFD = true, int(folder.Fd())
	return func() { _ = folder.Close() }, nil
}

// freeze stops or resumes every process of the sandbox. A frozen one can still be killed.
func (group cgroup) freeze(frozen bool) error {
	value := "0"
	if frozen {
		value = "1"
	}
	return os.WriteFile(group.path+"/cgroup.freeze", []byte(value), 0)
}

func (group cgroup) cpu() time.Duration {
	content, _ := os.ReadFile(group.path + "/cpu.stat")
	for line := range strings.Lines(string(content)) {
		if value, found := strings.CutPrefix(line, "usage_usec "); found {
			used, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			return time.Duration(used) * time.Microsecond
		}
	}
	return 0
}

func (group cgroup) number(file string) int64 {
	content, _ := os.ReadFile(filepath.Join(group.path, file)) //nolint:gosec // G304: a file of the kernel, named by this package.
	value, _ := strconv.ParseInt(strings.TrimSpace(string(content)), 10, 64)
	return value
}

// remove kills whatever is left, then waits for the kernel to let the cgroup go.
func (group cgroup) remove() error {
	if err := os.WriteFile(group.path+"/cgroup.kill", []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var err error
	for range 200 {
		if err = os.Remove(group.path); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("a sandbox does not stop: %w", err)
}
