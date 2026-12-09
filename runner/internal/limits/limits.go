// Package limits starts a backend under CPU/memory limits and samples its usage.
//
// Two modes (AGENTS.md §5):
//   - affinity: no privileges. CPU pinned via sched_setaffinity (pin-exec shim); memory is
//     enforced by the caller's watchdog using Sample().
//   - cgroup:   used automatically when /sys/fs/cgroup is writable with cgroup v2 delegation.
package limits

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dev-artistic/nosql-load-test/runner/internal/procstat"
	"github.com/dev-artistic/nosql-load-test/runner/internal/sysinfo"
)

type Mode string

const (
	ModeAffinity Mode = "affinity"
	ModeCgroup   Mode = "cgroup"
)

// Spec describes the limits for one backend process tree.
type Spec struct {
	RunID    string
	CPULimit float64 // cores (fractional only in cgroup mode)
	MemBytes int64
	CPUs     []int // cores the backend may run on
	Argv     []string
	Env      []string
	Dir      string
	Stdout   *os.File
}

// Sample is cumulative CPU time plus current memory for the backend's processes.
type Sample struct {
	At               time.Time
	UserNs, SystemNs int64
	MemBytes         int64 // RSS sum (affinity) or memory.current (cgroup)
	PeakBytes        int64 // memory.peak (cgroup only)
	Threads, Procs   int
	ThrottledPeriods int64 // cgroup only
	ThrottledNs      int64 // cgroup only
	OOMKills         int64 // cgroup only
}

// Handle controls a started backend.
type Handle interface {
	Pid() int
	Sample() (Sample, error)
	Kill()
	Wait() error
	Cleanup()
}

// Limiter starts processes under limits.
type Limiter interface {
	Mode() Mode
	Start(spec Spec) (Handle, error)
}

// New tries the cgroup mode and falls back to affinity. selfExe is the runner binary
// (used for the pin-exec shim). The returned string explains a fallback, if any.
func New(selfExe string) (Limiter, string) {
	cg, err := setupCgroup("/sys/fs/cgroup")
	if err == nil {
		return &cgroupLimiter{root: "/sys/fs/cgroup", self: selfExe, bench: cg}, ""
	}
	return &affinityLimiter{self: selfExe}, err.Error()
}

// pinnedArgv wraps argv with the runner's pin-exec shim.
func pinnedArgv(self string, cpus []int, argv []string) []string {
	return append([]string{self, "pin-exec", sysinfo.CPUList(cpus), "--"}, argv...)
}

// ----------------------------------------------------------------------------- affinity

type affinityLimiter struct{ self string }

func (l *affinityLimiter) Mode() Mode { return ModeAffinity }

func (l *affinityLimiter) Start(s Spec) (Handle, error) {
	argv := pinnedArgv(l.self, s.CPUs, s.Argv)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = s.Env, s.Dir
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &procHandle{cmd: cmd}, nil
}

type procHandle struct{ cmd *exec.Cmd }

func (h *procHandle) Pid() int { return h.cmd.Process.Pid }
func (h *procHandle) Sample() (Sample, error) {
	u, err := procstat.Group(h.cmd.Process.Pid)
	return Sample{
		At: time.Now(), UserNs: u.UserNs, SystemNs: u.SystemNs, MemBytes: u.RSSBytes,
		Threads: u.Threads, Procs: u.Procs,
	}, err
}
func (h *procHandle) Kill()       { _ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL) }
func (h *procHandle) Wait() error { return h.cmd.Wait() }
func (h *procHandle) Cleanup()    {}

// ----------------------------------------------------------------------------- cgroup

type cgroupLimiter struct {
	root, self, bench string
}

func (l *cgroupLimiter) Mode() Mode { return ModeCgroup }

// setupCgroup moves this container's processes into <root>/runner and creates <root>/bench
// with cpu, memory and cpuset delegated. Any failure means cgroup mode is unavailable.
func setupCgroup(root string) (string, error) {
	ctrl, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return "", fmt.Errorf("cgroup v2 not available: %w", err)
	}
	for _, c := range []string{"cpu", "memory", "cpuset"} {
		if !slices.Contains(strings.Fields(string(ctrl)), c) {
			return "", fmt.Errorf("cgroup controller %q not available", c)
		}
	}
	probe := filepath.Join(root, "bench-probe")
	if err := os.Mkdir(probe, 0o755); err != nil {
		return "", fmt.Errorf("cgroup filesystem not writable: %w", err)
	}
	_ = os.Remove(probe)

	runnerCg := filepath.Join(root, "runner")
	if err := os.MkdirAll(runnerCg, 0o755); err != nil {
		return "", err
	}
	procs, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil {
		return "", err
	}
	for _, pid := range strings.Fields(string(procs)) {
		if err := os.WriteFile(filepath.Join(runnerCg, "cgroup.procs"), []byte(pid), 0o644); err != nil {
			return "", fmt.Errorf("move pid %s: %w", pid, err)
		}
	}
	enable := []byte("+cpu +memory +cpuset")
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), enable, 0o644); err != nil {
		return "", fmt.Errorf("enable controllers: %w", err)
	}
	bench := filepath.Join(root, "bench")
	if err := os.MkdirAll(bench, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(bench, "cgroup.subtree_control"), enable, 0o644); err != nil {
		return "", fmt.Errorf("enable bench controllers: %w", err)
	}
	return bench, nil
}

func (l *cgroupLimiter) Start(s Spec) (Handle, error) {
	dir := filepath.Join(l.bench, s.RunID)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	const period = 100000
	writes := []struct {
		file, val string
		optional  bool
	}{
		{"cpuset.cpus", sysinfo.CPUList(s.CPUs), false},
		{"cpu.max", fmt.Sprintf("%d %d", int64(s.CPULimit*period), period), false},
		{"memory.max", strconv.FormatInt(s.MemBytes, 10), false},
		{"memory.swap.max", "0", true},
		{"memory.oom.group", "1", true},
	}
	for _, w := range writes {
		if err := os.WriteFile(filepath.Join(dir, w.file), []byte(w.val), 0o644); err != nil && !w.optional {
			_ = os.Remove(dir)
			return nil, fmt.Errorf("%s: %w", w.file, err)
		}
	}
	fd, err := syscall.Open(dir, syscall.O_DIRECTORY|syscall.O_RDONLY, 0)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	defer syscall.Close(fd)

	argv := pinnedArgv(l.self, s.CPUs, s.Argv)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = s.Env, s.Dir
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, UseCgroupFD: true, CgroupFD: fd}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	return &cgroupHandle{procHandle: procHandle{cmd: cmd}, dir: dir}, nil
}

type cgroupHandle struct {
	procHandle
	dir string
}

func (h *cgroupHandle) Sample() (Sample, error) {
	s := Sample{At: time.Now()}
	cpu, err := keyValues(filepath.Join(h.dir, "cpu.stat"))
	if err != nil {
		return s, err
	}
	s.UserNs = cpu["user_usec"] * 1000
	s.SystemNs = cpu["system_usec"] * 1000
	s.ThrottledPeriods = cpu["nr_throttled"]
	s.ThrottledNs = cpu["throttled_usec"] * 1000
	s.MemBytes = readInt(filepath.Join(h.dir, "memory.current"))
	s.PeakBytes = readInt(filepath.Join(h.dir, "memory.peak"))
	if ev, err := keyValues(filepath.Join(h.dir, "memory.events")); err == nil {
		s.OOMKills = ev["oom_kill"]
	}
	s.Procs = countLines(filepath.Join(h.dir, "cgroup.procs"))
	s.Threads = countLines(filepath.Join(h.dir, "cgroup.threads"))
	return s, nil
}

func (h *cgroupHandle) Kill() {
	if os.WriteFile(filepath.Join(h.dir, "cgroup.kill"), []byte("1"), 0o644) != nil {
		h.procHandle.Kill()
	}
}

func (h *cgroupHandle) Cleanup() {
	for i := 0; i < 50; i++ {
		if err := os.Remove(h.dir); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func keyValues(path string) (map[string]int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			m[f[0]] = n
		}
	}
	return m, nil
}

func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func countLines(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return len(strings.Fields(string(b)))
}
