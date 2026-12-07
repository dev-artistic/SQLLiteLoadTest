// Package sysinfo detects the container's CPU/memory allocation and assigns cores.
package sysinfo

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Allocation is what the container/VM gives us, and how cores are split.
type Allocation struct {
	AllowedCPUs   []int    `json:"allowed_cpus"`    // sched_getaffinity of the runner at startup
	AllocCPUs     float64  `json:"alloc_cpus"`      // min(len(allowed), cgroup cpu.max quota)
	AllocMemBytes int64    `json:"alloc_mem_bytes"` // cgroup memory.max or MemTotal
	ValkeyCPUs    []int    `json:"valkey_cpus"`
	RunnerCPUs    []int    `json:"runner_cpus"`
	BackendCPUs   []int    `json:"backend_cpus"`
	Isolated      bool     `json:"isolated"` // backend cores disjoint from valkey/runner
	Warnings      []string `json:"warnings"`
}

// Detect reads the allocation. loadgenCores is how many cores the runner/loadgen reserves.
func Detect(loadgenCores int) (*Allocation, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, fmt.Errorf("sched_getaffinity: %w", err)
	}
	a := &Allocation{}
	for i := 0; i < 1024; i++ {
		if set.IsSet(i) {
			a.AllowedCPUs = append(a.AllowedCPUs, i)
		}
	}
	a.AllocCPUs = float64(len(a.AllowedCPUs))
	if q, ok := cgroupCPUQuota(); ok && q < a.AllocCPUs {
		a.AllocCPUs = q
	}
	a.AllocMemBytes = memTotal()
	if m, ok := cgroupMemMax(); ok && m < a.AllocMemBytes {
		a.AllocMemBytes = m
	}

	n := len(a.AllowedCPUs)
	if loadgenCores < 1 {
		// Default: one load-generator core per four visible cores (min 1), so the HTTP client
		// can keep up with a multi-core backend.
		loadgenCores = max(1, n/4)
	}
	if n >= 2+loadgenCores {
		a.ValkeyCPUs = a.AllowedCPUs[:1]
		a.RunnerCPUs = a.AllowedCPUs[1 : 1+loadgenCores]
		a.BackendCPUs = a.AllowedCPUs[1+loadgenCores:]
		a.Isolated = true
		if len(a.BackendCPUs) < 2 {
			a.Warnings = append(a.Warnings, "fewer than 4 cores: only one core left for the backend; multi-threaded results are limited")
		}
	} else {
		a.ValkeyCPUs, a.RunnerCPUs, a.BackendCPUs = a.AllowedCPUs, a.AllowedCPUs, a.AllowedCPUs
		a.Warnings = append(a.Warnings, fmt.Sprintf("only %d core(s): backend, Valkey and load generator share cores; results are not isolated", n))
	}
	if a.AllocCPUs < float64(n) {
		a.Warnings = append(a.Warnings, fmt.Sprintf("container CPU quota (%.2f) is below its %d visible cores; core pinning still applies but the quota is shared by all processes", a.AllocCPUs, n))
	}
	return a, nil
}

// MaxCPULimit is the highest cpu_limit a run may request.
func (a *Allocation) MaxCPULimit(fractional bool) float64 {
	m := 0.8 * a.AllocCPUs
	if fractional {
		m = math.Floor(m*10) / 10
	} else {
		m = math.Floor(m)
	}
	if b := float64(len(a.BackendCPUs)); m > b {
		m = b
	}
	return m
}

// MaxMemMiB is the highest mem_limit_mib a run may request.
func (a *Allocation) MaxMemMiB() int64 {
	return int64(0.8 * float64(a.AllocMemBytes) / (1 << 20))
}

// CPUList renders cores as "2,3,5".
func CPUList(cpus []int) string {
	s := make([]string, len(cpus))
	for i, c := range cpus {
		s[i] = strconv.Itoa(c)
	}
	return strings.Join(s, ",")
}

// ParseCPUList parses "2,3,5" (no ranges needed: we generate it ourselves).
func ParseCPUList(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			return nil, fmt.Errorf("bad cpu list %q", s)
		}
		out = append(out, n)
	}
	return out, nil
}

// PinAllThreads pins every existing thread of this process to cpus. New threads inherit the
// mask from the thread that creates them, so the whole process stays pinned.
func PinAllThreads(cpus []int) error {
	var set unix.CPUSet
	for _, c := range cpus {
		set.Set(c)
	}
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return err
	}
	for _, e := range entries {
		tid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if err := unix.SchedSetaffinity(tid, &set); err != nil {
			return fmt.Errorf("pin tid %d: %w", tid, err)
		}
	}
	return nil
}

// PinExec pins the calling thread and execs argv; the exec'd process keeps the mask. Used by
// the "pin-exec" subcommand so the runner needs no external taskset binary.
func PinExec(cpus []int, argv []string, env []string) error {
	runtime.LockOSThread()
	var set unix.CPUSet
	for _, c := range cpus {
		set.Set(c)
	}
	if err := unix.SchedSetaffinity(0, &set); err != nil {
		return fmt.Errorf("sched_setaffinity: %w", err)
	}
	path, err := lookPath(argv[0])
	if err != nil {
		return err
	}
	return unix.Exec(path, argv, env)
}

func lookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range strings.Split(os.Getenv("PATH"), ":") {
		p := dir + "/" + name
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in PATH", name)
}

func cgroupCPUQuota() (float64, bool) {
	b, err := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) != 2 || f[0] == "max" {
		return 0, false
	}
	q, err1 := strconv.ParseFloat(f[0], 64)
	p, err2 := strconv.ParseFloat(f[1], 64)
	if err1 != nil || err2 != nil || p == 0 {
		return 0, false
	}
	return q / p, true
}

func cgroupMemMax() (int64, bool) {
	b, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

func memTotal() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "MemTotal:") {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 2 {
				kb, _ := strconv.ParseInt(fs[1], 10, 64)
				return kb * 1024
			}
		}
	}
	return 0
}
