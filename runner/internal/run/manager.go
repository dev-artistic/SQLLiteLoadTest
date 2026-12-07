// Package run orchestrates one load-test run at a time: start backend under limits,
// warm up, measure, sample resources, and write results.
package run

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/dev-artistic/nosql-load-test/runner/internal/limits"
	"github.com/dev-artistic/nosql-load-test/runner/internal/loadgen"
	"github.com/dev-artistic/nosql-load-test/runner/internal/procstat"
	"github.com/dev-artistic/nosql-load-test/runner/internal/stats"
	"github.com/dev-artistic/nosql-load-test/runner/internal/store"
	"github.com/dev-artistic/nosql-load-test/runner/internal/sysinfo"
)

const (
	MaxOps         = 5_000_000
	MaxConcurrency = 512
	MaxPoolIDs     = 100_000
	sampleInterval = 50 * time.Millisecond
	progressEvery  = 250 * time.Millisecond
	healthTimeout  = 30 * time.Second
)

var (
	ErrBusy     = errors.New("a run is already in progress")
	ErrNotFound = errors.New("run not found")
)

// Backend is how to start one backend.
type Backend struct {
	Name          string   `json:"name"`
	Label         string   `json:"label"`
	Argv          []string `json:"-"`
	Dir           string   `json:"-"`
	ArtifactPath  string   `json:"-"`
	ArtifactBytes int64    `json:"artifact_bytes"`
	Available     bool     `json:"available"`
}

// Config for the manager.
type Config struct {
	Backends    map[string]*Backend
	BackendPort int
	ValkeyAddr  string
	ResultsDir  string
	SelfExe     string
	LogFile     *os.File
}

// EnvInfo is served at /api/env and saved as env.json with each run.
type EnvInfo struct {
	Allocation  *sysinfo.Allocation `json:"allocation"`
	LimitsMode  limits.Mode         `json:"limits_mode"`
	LimitsNote  string              `json:"limits_note,omitempty"`
	MaxCPULimit float64             `json:"max_cpu_limit"`
	MaxMemMiB   int64               `json:"max_mem_mib"`
	Fractional  bool                `json:"fractional_cpu"`
	Backends    []*Backend          `json:"backends"`
	Versions    map[string]string   `json:"versions"`
	GitSHA      string              `json:"git_sha"`
	Hostname    string              `json:"hostname"`
	Kernel      string              `json:"kernel"`
	Limits      map[string]any      `json:"input_limits"`
}

// Request is the user's run configuration.
type Request struct {
	Backend      string  `json:"backend"`
	Mode         string  `json:"mode"` // single | multi
	CPULimit     float64 `json:"cpu_limit"`
	MemLimitMiB  int64   `json:"mem_limit_mib"`
	Writes       int     `json:"writes"`
	Reads        int     `json:"reads"`
	ReadHitPct   float64 `json:"read_hit_pct"`
	Concurrency  int     `json:"concurrency"`
	PayloadBytes int     `json:"payload_bytes"`
}

// ValidationError lists per-field problems.
type ValidationError map[string]string

func (v ValidationError) Error() string { return "invalid request" }

// Event is pushed to SSE subscribers.
type Event struct {
	Type string `json:"type"` // state | summary
	Data any    `json:"data"`
}

// State is the live progress of a run.
type State struct {
	RunID     string  `json:"run_id"`
	Phase     string  `json:"phase"`
	Status    string  `json:"status"` // running | completed | failed | aborted | mem_cap_exceeded
	Done      int64   `json:"done"`
	Total     int64   `json:"total"`
	ElapsedS  float64 `json:"elapsed_s"`
	OpsPerSec float64 `json:"ops_per_sec"`
	CPUPct    float64 `json:"cpu_pct"`
	MemMiB    float64 `json:"mem_mib"`
	Message   string  `json:"message,omitempty"`
}

type Manager struct {
	cfg   Config
	env   *EnvInfo
	lim   limits.Limiter
	alloc *sysinfo.Allocation
	db    *store.Store

	mu     sync.Mutex
	active *Run
}

func NewManager(cfg Config, env *EnvInfo, lim limits.Limiter, alloc *sysinfo.Allocation, db *store.Store) *Manager {
	return &Manager{cfg: cfg, env: env, lim: lim, alloc: alloc, db: db}
}

func (m *Manager) Env() *EnvInfo { return m.env }

func (m *Manager) Validate(r *Request) ValidationError {
	v := ValidationError{}
	if b, ok := m.cfg.Backends[r.Backend]; !ok || !b.Available {
		v["backend"] = "unknown or unavailable backend"
	}
	if r.Mode != "single" && r.Mode != "multi" {
		v["mode"] = "must be single or multi"
	}
	maxCPU := m.env.MaxCPULimit
	switch {
	case r.CPULimit <= 0:
		v["cpu_limit"] = "must be greater than 0"
	case r.CPULimit > maxCPU+1e-9:
		v["cpu_limit"] = fmt.Sprintf("must be at most %g cores (80%% of %.2f allocated, limited to %d backend cores)",
			maxCPU, m.alloc.AllocCPUs, len(m.alloc.BackendCPUs))
	case !m.env.Fractional && r.CPULimit != math.Trunc(r.CPULimit):
		v["cpu_limit"] = "must be a whole number of cores in affinity mode"
	case m.env.Fractional && math.Abs(r.CPULimit*10-math.Round(r.CPULimit*10)) > 1e-9:
		v["cpu_limit"] = "at most one decimal place"
	}
	if r.MemLimitMiB < 16 || r.MemLimitMiB > m.env.MaxMemMiB {
		v["mem_limit_mib"] = fmt.Sprintf("must be between 16 and %d MiB (80%% of allocated memory)", m.env.MaxMemMiB)
	}
	if r.Writes < 0 || r.Reads < 0 || r.Writes+r.Reads == 0 {
		v["ops"] = "enter writes and/or reads (at least one operation)"
	} else if r.Writes+r.Reads > MaxOps {
		v["ops"] = fmt.Sprintf("writes + reads must be at most %d", MaxOps)
	}
	if r.ReadHitPct < 0 || r.ReadHitPct > 100 {
		v["read_hit_pct"] = "must be between 0 and 100"
	}
	if r.Concurrency < 1 || r.Concurrency > MaxConcurrency {
		v["concurrency"] = fmt.Sprintf("must be between 1 and %d", MaxConcurrency)
	}
	switch r.PayloadBytes {
	case 256, 4096, 16384:
	default:
		v["payload_bytes"] = "must be 256, 4096 or 16384"
	}
	if len(v) == 0 {
		return nil
	}
	return v
}

// Start validates and launches a run in the background.
func (m *Manager) Start(req Request) (*Run, error) {
	if v := m.Validate(&req); v != nil {
		return nil, v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil {
		return nil, ErrBusy
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	id := fmt.Sprintf("%s-%s-%s-%s", time.Now().UTC().Format("20060102-150405"), req.Backend, req.Mode, hex.EncodeToString(rb[:2]))
	ctx, cancel := context.WithCancel(context.Background())
	r := &Run{
		ID: id, Req: req, m: m, cancel: cancel, subs: map[chan Event]struct{}{},
		seed:  binary.LittleEndian.Uint64(rb[:]),
		state: State{RunID: id, Phase: "queued", Status: "running", Total: int64(req.Writes + req.Reads)},
	}
	m.active = r
	go r.execute(ctx)
	return r, nil
}

// Active returns the running run, if any.
func (m *Manager) Active() *Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

func (m *Manager) finish(r *Run) {
	m.mu.Lock()
	if m.active == r {
		m.active = nil
	}
	m.mu.Unlock()
}

// Clear empties Valkey (FLUSHDB ASYNC). Refused while a run is active.
func (m *Manager) Clear(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil {
		return ErrBusy
	}
	return m.db.Clear(ctx)
}

func (m *Manager) DBStats(ctx context.Context) (store.Stats, error) { return m.db.Stats(ctx) }

// Summary reads a finished run's summary.json.
func (m *Manager) Summary(id string) ([]byte, error) {
	if filepath.Base(id) != id || id == "" || id[0] == '.' {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(resultsPath(m.cfg.ResultsDir, id, "summary.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// HistoryItem is one row in the history table.
type HistoryItem struct {
	RunID      string      `json:"run_id"`
	Status     string      `json:"status"`
	StartedAt  time.Time   `json:"started_at"`
	Request    Request     `json:"request"`
	LimitsMode limits.Mode `json:"limits_mode"`
	OpsPerSec  float64     `json:"ops_per_sec"`
	WriteP99   *float64    `json:"write_p99_ms,omitempty"`
	ReadP99    *float64    `json:"read_p99_ms,omitempty"`
	CPUSec     float64     `json:"cpu_sec"`
	PeakMiB    float64     `json:"peak_mib"`
	ErrorRate  float64     `json:"error_rate"`
}

func (m *Manager) History() ([]HistoryItem, error) {
	entries, err := os.ReadDir(m.cfg.ResultsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []HistoryItem{}, nil
		}
		return nil, err
	}
	out := []HistoryItem{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.cfg.ResultsDir, e.Name(), "summary.json"))
		if err != nil {
			continue
		}
		var s Summary
		if json.Unmarshal(b, &s) != nil || s.SchemaVersion != SchemaVersion {
			continue
		}
		h := HistoryItem{
			RunID: s.RunID, Status: s.Status, StartedAt: s.StartedAt, Request: s.Request,
			LimitsMode: s.Config.LimitsMode, OpsPerSec: s.Run.OpsPerSec, CPUSec: s.CPU.TotalSec,
			PeakMiB: s.Memory.PeakMiB, ErrorRate: s.Run.ErrorRate,
		}
		if s.Writes != nil {
			p := s.Writes.Latency.P99
			h.WriteP99 = &p
		}
		if s.Reads != nil {
			p := s.Reads.Latency.P99
			h.ReadP99 = &p
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out, nil
}

// ----------------------------------------------------------------------------- Run

type Run struct {
	ID     string
	Req    Request
	m      *Manager
	cancel context.CancelFunc
	seed   uint64

	mu      sync.Mutex
	state   State
	subs    map[chan Event]struct{}
	final   *Summary
	aborted bool
}

// Subscribe returns a channel of events plus the current state. The channel is closed when
// the run finishes (after the summary event).
func (r *Run) Subscribe() (chan Event, State, *Summary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return nil, r.state, r.final
	}
	ch := make(chan Event, 64)
	r.subs[ch] = struct{}{}
	return ch, r.state, nil
}

func (r *Run) Unsubscribe(ch chan Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.subs[ch]; ok {
		delete(r.subs, ch)
		close(ch)
	}
}

func (r *Run) Abort() {
	r.mu.Lock()
	r.aborted = true
	r.mu.Unlock()
	r.cancel()
}

func (r *Run) setState(f func(*State)) {
	r.mu.Lock()
	f(&r.state)
	st := r.state
	for ch := range r.subs {
		select {
		case ch <- Event{Type: "state", Data: st}:
		default: // slow subscriber: drop this update
		}
	}
	r.mu.Unlock()
}

func (r *Run) phase(p string) { r.setState(func(s *State) { s.Phase = p; s.Message = "" }) }

func (r *Run) publishFinal(s *Summary) {
	r.mu.Lock()
	r.final = s
	r.state.Status = s.Status
	r.state.Phase = "done"
	r.state.Message = s.Error
	for ch := range r.subs {
		select {
		case ch <- Event{Type: "state", Data: r.state}:
		default:
		}
		ch <- Event{Type: "summary", Data: s}
		close(ch)
	}
	r.subs = map[chan Event]struct{}{}
	r.mu.Unlock()
}

func (r *Run) execute(ctx context.Context) {
	m := r.m
	defer m.finish(r)
	defer r.cancel()

	req := r.Req
	be := m.cfg.Backends[req.Backend]
	threads := 1
	if req.Mode == "multi" {
		threads = int(math.Ceil(req.CPULimit))
	}
	cpus := m.alloc.BackendCPUs[:int(math.Ceil(req.CPULimit))]
	s := &Summary{
		SchemaVersion: SchemaVersion, RunID: r.ID, Status: "completed", StartedAt: time.Now().UTC(),
		Request: req, ArtifactBytes: be.ArtifactBytes, Env: m.env, Warnings: []string{},
		Config: RunConfig{
			LimitsMode: m.lim.Mode(), BackendCPUs: cpus, Threads: threads, Connections: threads, Seed: r.seed,
		},
		Memory: MemStats{LimitMiB: req.MemLimitMiB},
	}
	s.Warnings = append(s.Warnings, m.alloc.Warnings...)

	fail := func(status, msg string) {
		s.Status, s.Error = status, msg
	}
	// sampled returns every resource sample of the backend's lifetime (set once it starts), so
	// peak memory is reported even when a run ends early (e.g. killed at the memory cap).
	var sampled func() ([]limits.Sample, bool)
	defer func() {
		if sampled != nil {
			all, capExceeded := sampled()
			fillLifetimeMemory(s, all, capExceeded)
		}
		s.FinishedAt = time.Now().UTC()
		r.mu.Lock()
		if r.aborted && s.Status == "completed" {
			s.Status, s.Error = "aborted", "aborted by user"
		}
		r.mu.Unlock()
		if err := m.writeResults(s); err != nil {
			s.Warnings = append(s.Warnings, "could not write results: "+err.Error())
		}
		r.publishFinal(s)
	}()

	bg := context.Background()

	// 1. Pre-run snapshot and id pool (not measured).
	r.phase("sampling_ids")
	var poolIDs []string
	if req.Reads > 0 {
		ids, err := m.db.SampleIDs(bg, MaxPoolIDs)
		if err != nil {
			fail("failed", "scan existing ids: "+err.Error())
			return
		}
		poolIDs = ids
	}
	s.Config.PoolSize = len(poolIDs)

	// 2. Start the backend under its limits.
	r.phase("starting_backend")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/tmp",
		"PORT=" + strconv.Itoa(m.cfg.BackendPort),
		"VALKEY_ADDR=" + m.cfg.ValkeyAddr,
		"BENCH_MODE=" + req.Mode,
		"BENCH_THREADS=" + strconv.Itoa(threads),
		"GOMAXPROCS=" + strconv.Itoa(threads),
		"NODE_ENV=production",
	}
	startAt := time.Now()
	h, err := m.lim.Start(limits.Spec{
		RunID: r.ID, CPULimit: req.CPULimit, MemBytes: req.MemLimitMiB << 20, CPUs: cpus,
		Argv: be.Argv, Env: env, Dir: be.Dir, Stdout: m.cfg.LogFile,
	})
	if err != nil {
		fail("failed", "start backend: "+err.Error())
		return
	}
	exited := make(chan struct{})
	go func() { _ = h.Wait(); close(exited) }()
	defer func() {
		h.Kill()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
		h.Cleanup()
	}()

	// Sampler + memory watchdog for the whole backend lifetime.
	var smu sync.Mutex
	var samples []limits.Sample
	var capExceeded bool
	memLimit := req.MemLimitMiB << 20
	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		t := time.NewTicker(sampleInterval)
		defer t.Stop()
		for {
			smp, err := h.Sample()
			if err == nil {
				smu.Lock()
				samples = append(samples, smp)
				over := (m.lim.Mode() == limits.ModeAffinity && smp.MemBytes > memLimit) || smp.OOMKills > 0
				if over && !capExceeded {
					capExceeded = true
					h.Kill()
					r.cancel()
				}
				smu.Unlock()
			}
			select {
			case <-stopSampler:
				return
			case <-t.C:
			}
		}
	}()
	sampled = func() ([]limits.Sample, bool) {
		smu.Lock()
		defer smu.Unlock()
		return samples, capExceeded
	}
	defer func() {
		select {
		case <-stopSampler:
		default:
			close(stopSampler)
		}
		<-samplerDone
	}()
	go func() {
		select {
		case <-exited:
			r.cancel()
		case <-ctx.Done():
		}
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", m.cfg.BackendPort)
	if err := waitHealthy(ctx, baseURL, exited); err != nil {
		if capExceeded {
			fail("mem_cap_exceeded", "backend exceeded the memory cap during startup")
		} else {
			fail("failed", "backend did not become healthy: "+err.Error())
		}
		return
	}
	s.StartupMs = stats.Round(float64(time.Since(startAt).Microseconds())/1000, 1)

	// 3. Warm-up (discarded), then remove the items it wrote.
	warm := loadgen.Plan{Concurrency: req.Concurrency, PayloadBytes: req.PayloadBytes, HitPct: req.ReadHitPct, Seed: r.seed ^ 0xa5a5}
	total := req.Writes + req.Reads
	warmOps := max(100, total*2/100)
	warm.Writes = int(math.Round(float64(warmOps) * float64(req.Writes) / float64(total)))
	warm.Reads = warmOps - warm.Writes
	s.Config.WarmupOps = warmOps
	r.setState(func(st *State) { st.Phase = "warmup"; st.Done = 0; st.Total = int64(warmOps) })
	var wprog loadgen.Progress
	stopProg := r.progressLoop(&wprog, h, &smu, &samples, req.CPULimit)
	warmRes := loadgen.Run(ctx, baseURL, warm, loadgen.NewPool(append([]string(nil), poolIDs...)), false, &wprog)
	stopProg()
	if ctx.Err() != nil {
		r.endEarly(s, capExceeded, exited, fail)
		return
	}
	r.phase("cleanup_warmup")
	if removed, err := m.db.RemoveItems(bg, warmRes.WrittenIDs); err != nil {
		fail("failed", "remove warm-up items: "+err.Error())
		return
	} else {
		s.Valkey.WarmupRemoved = removed
	}

	// 4. Measured phase.
	before, err := m.db.Stats(bg)
	if err != nil {
		fail("failed", "valkey stats: "+err.Error())
		return
	}
	s.Valkey.Before = before
	plan := loadgen.Plan{
		Writes: req.Writes, Reads: req.Reads, HitPct: req.ReadHitPct, Concurrency: req.Concurrency,
		PayloadBytes: req.PayloadBytes, Seed: r.seed,
	}
	r.setState(func(st *State) { st.Phase = "measuring"; st.Done = 0; st.Total = int64(total) })
	selfBefore, _ := procstat.Self()
	first, _ := h.Sample()
	var prog loadgen.Progress
	stopProg = r.progressLoop(&prog, h, &smu, &samples, req.CPULimit)
	res := loadgen.Run(ctx, baseURL, plan, loadgen.NewPool(poolIDs), true, &prog)
	stopProg()
	last, lastErr := h.Sample()
	selfAfter, _ := procstat.Self()

	// 5. Finish: stop sampling, snapshot Valkey, build the summary.
	r.phase("finishing")
	close(stopSampler)
	<-samplerDone
	all, _ := sampled()
	var window []limits.Sample
	for _, smp := range all {
		if !smp.At.Before(first.At) && !smp.At.After(last.At) {
			window = append(window, smp)
		}
	}
	if lastErr == nil {
		window = append(append([]limits.Sample{first}, window...), last)
	}
	s.build(res, window, req.CPULimit)

	elapsed := res.Elapsed.Seconds()
	if lastErr == nil {
		s.CPU.UserSec = stats.Round(float64(last.UserNs-first.UserNs)/1e9, 3)
		s.CPU.SystemSec = stats.Round(float64(last.SystemNs-first.SystemNs)/1e9, 3)
		s.CPU.TotalSec = stats.Round(s.CPU.UserSec+s.CPU.SystemSec, 3)
		if elapsed > 0 {
			s.CPU.AvgPctOfLimit = stats.Round(100*s.CPU.TotalSec/(elapsed*req.CPULimit), 1)
		}
		if m.lim.Mode() == limits.ModeCgroup {
			tp := last.ThrottledPeriods - first.ThrottledPeriods
			tm := stats.Round(float64(last.ThrottledNs-first.ThrottledNs)/1e6, 1)
			s.CPU.ThrottledPeriods, s.CPU.ThrottledMs = &tp, &tm
		}
	}
	for _, p := range s.Timeseries {
		s.CPU.PeakPctOfLimit = math.Max(s.CPU.PeakPctOfLimit, p.CPUPct)
	}
	var memSum int64
	for _, smp := range window {
		memSum += smp.MemBytes
	}
	if len(window) > 0 {
		s.Memory.AvgMiB = stats.Round(float64(memSum)/float64(len(window))/(1<<20), 1)
	}
	if s.CPU.TotalSec > 0 {
		s.Efficiency.OpsPerCPUSec = stats.Round(float64(s.Run.Success)/s.CPU.TotalSec, 1)
	}

	lgCores := len(m.alloc.RunnerCPUs)
	s.Loadgen.Cores = lgCores
	if elapsed > 0 {
		lg := float64((selfAfter.UserNs+selfAfter.SystemNs)-(selfBefore.UserNs+selfBefore.SystemNs)) / 1e9
		s.Loadgen.CPUPctOfCores = stats.Round(100*lg/(elapsed*float64(lgCores)), 1)
		if s.Loadgen.CPUPctOfCores > 90 && m.alloc.Isolated {
			s.Warnings = append(s.Warnings, fmt.Sprintf(
				"load generator used %.0f%% of its %d core(s): throughput may be limited by the load generator, not the backend (set LOADGEN_CORES)",
				s.Loadgen.CPUPctOfCores, lgCores))
		}
	}

	if after, err := m.db.Stats(bg); err == nil {
		s.Valkey.After = after
		s.Valkey.CommandsDelta = after.CommandsProcessed - before.CommandsProcessed
		s.Valkey.UsedMemoryDelta = after.UsedMemory - before.UsedMemory
		s.Valkey.CounterDelta = after.ItemsCount - before.ItemsCount
		writesOK := 0
		if s.Writes != nil {
			writesOK = s.Writes.Success
		}
		s.Valkey.Consistent = s.Valkey.CounterDelta == int64(writesOK) &&
			after.ItemKeys-before.ItemKeys == int64(writesOK)
		if !s.Valkey.Consistent {
			s.Warnings = append(s.Warnings, fmt.Sprintf(
				"consistency check failed: counter Δ %d, keys Δ %d, successful writes %d (timeouts may have completed server-side)",
				s.Valkey.CounterDelta, after.ItemKeys-before.ItemKeys, writesOK))
		}
		if writesOK > 0 {
			k := stats.Round(float64(s.Valkey.UsedMemoryDelta)/1024/float64(writesOK)*1000, 1)
			s.Efficiency.ValkeyKiBPer1kItems = &k
		}
	} else {
		s.Warnings = append(s.Warnings, "valkey stats after run: "+err.Error())
	}

	if ctx.Err() != nil {
		r.endEarly(s, capExceeded, exited, fail)
	}
}

// fillLifetimeMemory sets peak memory, thread/process maxima and cap kills from all samples.
func fillLifetimeMemory(s *Summary, all []limits.Sample, capExceeded bool) {
	var peak float64
	for _, smp := range all {
		peak = math.Max(peak, float64(max(smp.MemBytes, smp.PeakBytes))/(1<<20))
		s.Memory.MaxThreads = max(s.Memory.MaxThreads, smp.Threads)
		s.Memory.MaxProcs = max(s.Memory.MaxProcs, smp.Procs)
		s.Memory.CapKills = max(s.Memory.CapKills, smp.OOMKills)
	}
	s.Memory.PeakMiB = stats.Round(peak, 1)
	if capExceeded && s.Memory.CapKills == 0 {
		s.Memory.CapKills = 1
	}
}

func (r *Run) endEarly(s *Summary, capExceeded bool, exited chan struct{}, fail func(string, string)) {
	r.mu.Lock()
	aborted := r.aborted
	r.mu.Unlock()
	switch {
	case capExceeded:
		fail("mem_cap_exceeded", fmt.Sprintf("backend exceeded the %d MiB memory cap and was killed", s.Request.MemLimitMiB))
	case aborted:
		fail("aborted", "aborted by user")
	default:
		select {
		case <-exited:
			fail("failed", "backend process exited unexpectedly")
		default:
			fail("failed", "run cancelled")
		}
	}
}

// progressLoop publishes progress every 250 ms until the returned stop func is called.
func (r *Run) progressLoop(p *loadgen.Progress, h limits.Handle, smu *sync.Mutex, samples *[]limits.Sample, cpuLimit float64) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		var lastDone int64
		lastT := start
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				d := p.Done.Load()
				rate := float64(d-lastDone) / now.Sub(lastT).Seconds()
				lastDone, lastT = d, now
				var cpu, mem float64
				smu.Lock()
				if n := len(*samples); n >= 2 {
					a, b := (*samples)[max(0, n-6)], (*samples)[n-1]
					if dt := b.At.Sub(a.At).Nanoseconds(); dt > 0 {
						cpu = 100 * float64((b.UserNs+b.SystemNs)-(a.UserNs+a.SystemNs)) / float64(dt) / cpuLimit
					}
					mem = float64(b.MemBytes) / (1 << 20)
				}
				smu.Unlock()
				r.setState(func(s *State) {
					s.Done = d
					s.ElapsedS = stats.Round(now.Sub(start).Seconds(), 2)
					s.OpsPerSec = stats.Round(rate, 0)
					s.CPUPct = stats.Round(cpu, 1)
					s.MemMiB = stats.Round(mem, 1)
				})
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		r.setState(func(s *State) { s.Done = p.Done.Load() })
	}
}

func waitHealthy(ctx context.Context, base string, exited chan struct{}) error {
	c := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(healthTimeout)
	for {
		resp, err := c.Get(base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-exited:
			return errors.New("backend process exited")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (m *Manager) writeResults(s *Summary) error {
	dir := filepath.Join(m.cfg.ResultsDir, s.RunID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), b, 0o644); err != nil {
		return err
	}
	eb, _ := json.MarshalIndent(m.env, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "env.json"), eb, 0o644); err != nil {
		return err
	}
	return writeTimeseriesCSV(filepath.Join(dir, "timeseries.csv"), s.Timeseries)
}

// Snapshot returns the current live state.
func (r *Run) Snapshot() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}
