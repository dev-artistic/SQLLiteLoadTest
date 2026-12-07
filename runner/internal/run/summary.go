package run

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/dev-artistic/nosql-load-test/runner/internal/limits"
	"github.com/dev-artistic/nosql-load-test/runner/internal/loadgen"
	"github.com/dev-artistic/nosql-load-test/runner/internal/stats"
	"github.com/dev-artistic/nosql-load-test/runner/internal/store"
)

// SchemaVersion of summary.json. Bump on any breaking change (AGENTS.md §6).
const SchemaVersion = 1

type Summary struct {
	SchemaVersion int       `json:"schema_version"`
	RunID         string    `json:"run_id"`
	Status        string    `json:"status"` // completed | failed | aborted | mem_cap_exceeded
	Error         string    `json:"error,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	Request       Request   `json:"request"`
	Config        RunConfig `json:"config"`
	StartupMs     float64   `json:"startup_ms"`
	ArtifactBytes int64     `json:"artifact_bytes"`
	Run           RunStats  `json:"run"`
	Writes        *OpStats  `json:"writes,omitempty"`
	Reads         *OpStats  `json:"reads,omitempty"`
	CPU           CPUStats  `json:"cpu"`
	Memory        MemStats  `json:"memory"`
	Efficiency    Effic     `json:"efficiency"`
	Valkey        ValkeyRun `json:"valkey"`
	Loadgen       LoadgenSt `json:"loadgen"`
	Timeseries    []Point   `json:"timeseries"`
	Warnings      []string  `json:"warnings"`
	Env           *EnvInfo  `json:"env,omitempty"`
}

type RunConfig struct {
	LimitsMode  limits.Mode `json:"limits_mode"`
	BackendCPUs []int       `json:"backend_cpus"`
	Threads     int         `json:"threads"`
	Connections int         `json:"valkey_connections"`
	Seed        uint64      `json:"seed,string"` // string: exceeds JS safe-integer range
	WarmupOps   int         `json:"warmup_ops"`
	PoolSize    int         `json:"initial_id_pool"`
}

type RunStats struct {
	WallMs       float64 `json:"wall_ms"`
	TotalOps     int     `json:"total_ops"`
	CompletedOps int     `json:"completed_ops"`
	OpsPerSec    float64 `json:"ops_per_sec"`
	Success      int     `json:"success"`
	Errors       int     `json:"errors"`
	Timeouts     int     `json:"timeouts"`
	ErrorRate    float64 `json:"error_rate"`
}

type OpStats struct {
	Requested    int            `json:"requested"`
	Completed    int            `json:"completed"`
	Success      int            `json:"success"`
	Errors       int            `json:"errors"`
	Timeouts     int            `json:"timeouts"`
	OpsPerSec    float64        `json:"ops_per_sec"`
	Latency      stats.Latency  `json:"latency_ms"`
	Histogram    []stats.Bucket `json:"histogram"`
	StatusCounts map[string]int `json:"status_counts"`
	Hits         *int           `json:"hits,omitempty"`
	Mocks        *int           `json:"mocks,omitempty"`
	RequestedHit *float64       `json:"requested_hit_pct,omitempty"`
	ActualHit    *float64       `json:"actual_hit_pct,omitempty"`
}

type CPUStats struct {
	UserSec          float64  `json:"user_sec"`
	SystemSec        float64  `json:"system_sec"`
	TotalSec         float64  `json:"total_sec"`
	AvgPctOfLimit    float64  `json:"avg_pct_of_limit"`
	PeakPctOfLimit   float64  `json:"peak_pct_of_limit"`
	ThrottledPeriods *int64   `json:"throttled_periods,omitempty"`
	ThrottledMs      *float64 `json:"throttled_ms,omitempty"`
}

type MemStats struct {
	PeakMiB    float64 `json:"peak_mib"`
	AvgMiB     float64 `json:"avg_mib"`
	LimitMiB   int64   `json:"limit_mib"`
	CapKills   int64   `json:"cap_kills"`
	MaxThreads int     `json:"max_threads"`
	MaxProcs   int     `json:"max_procs"`
}

type Effic struct {
	OpsPerCPUSec        float64  `json:"ops_per_cpu_sec"`
	ValkeyKiBPer1kItems *float64 `json:"valkey_kib_per_1k_items,omitempty"`
}

type ValkeyRun struct {
	Before          store.Stats `json:"before"`
	After           store.Stats `json:"after"`
	CommandsDelta   int64       `json:"commands_delta"`
	UsedMemoryDelta int64       `json:"used_memory_delta"`
	CounterDelta    int64       `json:"counter_delta"`
	Consistent      bool        `json:"consistent"`
	WarmupRemoved   int64       `json:"warmup_items_removed"`
}

type LoadgenSt struct {
	CPUPctOfCores float64 `json:"cpu_pct_of_cores"`
	Cores         int     `json:"cores"`
}

type Point struct {
	T        int     `json:"t"`
	WriteOps int     `json:"write_ops"`
	ReadOps  int     `json:"read_ops"`
	Errors   int     `json:"errors"`
	P99Ms    float64 `json:"p99_ms"`
	CPUPct   float64 `json:"cpu_pct"`
	MemMiB   float64 `json:"mem_mib"`
}

// build fills the load, latency and time-series parts of the summary.
func (s *Summary) build(res loadgen.Result, samples []limits.Sample, cpuLimit float64) {
	var wLat, rLat []uint32
	w := &OpStats{Requested: s.Request.Writes, StatusCounts: map[string]int{}}
	r := &OpStats{Requested: s.Request.Reads, StatusCounts: map[string]int{}}
	hits, mocks := 0, 0
	secs := int(math.Ceil(res.Elapsed.Seconds()))
	pts := make([]Point, secs)
	perSec := make([][]uint32, secs)
	for i := range pts {
		pts[i].T = i + 1
	}
	for _, rec := range res.Records {
		if rec.Outcome == loadgen.NotRun {
			continue
		}
		op := w
		if rec.Kind == loadgen.Read {
			op = r
		}
		op.Completed++
		op.StatusCounts[statusKey(rec)]++
		switch rec.Outcome {
		case loadgen.OK:
			op.Success++
		case loadgen.Hit:
			op.Success++
			hits++
		case loadgen.Mock:
			op.Success++
			mocks++
		case loadgen.Timeout:
			op.Timeouts++
		default:
			op.Errors++
		}
		if rec.Kind == loadgen.Read {
			rLat = append(rLat, rec.LatUs)
		} else {
			wLat = append(wLat, rec.LatUs)
		}
		sec := int((uint64(rec.StartUs) + uint64(rec.LatUs)) / 1e6)
		if sec >= secs {
			sec = secs - 1
		}
		if sec >= 0 {
			if rec.Kind == loadgen.Read {
				pts[sec].ReadOps++
			} else {
				pts[sec].WriteOps++
			}
			if rec.Outcome == loadgen.Error || rec.Outcome == loadgen.Timeout {
				pts[sec].Errors++
			}
			perSec[sec] = append(perSec[sec], rec.LatUs)
		}
	}
	elapsed := res.Elapsed.Seconds()
	for _, x := range []struct {
		op  *OpStats
		lat []uint32
	}{{w, wLat}, {r, rLat}} {
		x.op.Latency, x.op.Histogram = stats.Summarize(x.lat)
		if elapsed > 0 {
			x.op.OpsPerSec = stats.Round(float64(x.op.Completed)/elapsed, 1)
		}
	}
	if s.Request.Reads > 0 {
		req := s.Request.ReadHitPct
		r.Hits, r.Mocks, r.RequestedHit = &hits, &mocks, &req
		if hits+mocks > 0 {
			a := stats.Round(100*float64(hits)/float64(hits+mocks), 2)
			r.ActualHit = &a
		}
		s.Reads = r
	}
	if s.Request.Writes > 0 {
		s.Writes = w
	}

	s.Run = RunStats{
		WallMs:       stats.Round(res.Elapsed.Seconds()*1000, 1),
		TotalOps:     len(res.Records),
		CompletedOps: w.Completed + r.Completed,
		Success:      w.Success + r.Success,
		Errors:       w.Errors + r.Errors,
		Timeouts:     w.Timeouts + r.Timeouts,
	}
	if elapsed > 0 {
		s.Run.OpsPerSec = stats.Round(float64(s.Run.CompletedOps)/elapsed, 1)
	}
	if s.Run.CompletedOps > 0 {
		s.Run.ErrorRate = stats.Round(float64(s.Run.Errors+s.Run.Timeouts)/float64(s.Run.CompletedOps), 6)
	}

	// Per-second p99 and resource usage.
	for i := range pts {
		if len(perSec[i]) > 0 {
			sort.Slice(perSec[i], func(a, b int) bool { return perSec[i][a] < perSec[i][b] })
			pts[i].P99Ms = float64(stats.Percentile(perSec[i], 99)) / 1000
		}
		t0 := res.Started.Add(time.Duration(i) * time.Second)
		t1 := t0.Add(time.Second)
		a, b := sampleAt(samples, t0), sampleAt(samples, t1)
		if a != nil && b != nil && b.At.After(a.At) && cpuLimit > 0 {
			cpu := float64((b.UserNs+b.SystemNs)-(a.UserNs+a.SystemNs)) / float64(b.At.Sub(a.At).Nanoseconds())
			pts[i].CPUPct = stats.Round(100*cpu/cpuLimit, 1)
		}
		var maxMem int64
		for _, smp := range samples {
			if !smp.At.Before(t0) && smp.At.Before(t1) && smp.MemBytes > maxMem {
				maxMem = smp.MemBytes
			}
		}
		pts[i].MemMiB = stats.Round(float64(maxMem)/(1<<20), 1)
	}
	s.Timeseries = pts
}

// sampleAt returns the last sample at or before t (or the first one after, if none).
func sampleAt(samples []limits.Sample, t time.Time) *limits.Sample {
	var best *limits.Sample
	for i := range samples {
		if !samples[i].At.After(t) {
			best = &samples[i]
		} else {
			if best == nil {
				best = &samples[i]
			}
			break
		}
	}
	return best
}

func statusKey(rec loadgen.Record) string {
	switch rec.Outcome {
	case loadgen.Timeout:
		return "timeout"
	case loadgen.Hit:
		return "200_db"
	case loadgen.Mock:
		return "200_mock"
	}
	if rec.Status == 0 {
		return "transport_error"
	}
	return strconv.Itoa(int(rec.Status))
}

func writeTimeseriesCSV(path string, pts []Point) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"t_sec", "write_ops", "read_ops", "errors", "p99_ms", "cpu_pct_of_limit", "mem_mib"})
	for _, p := range pts {
		_ = w.Write([]string{
			strconv.Itoa(p.T), strconv.Itoa(p.WriteOps), strconv.Itoa(p.ReadOps), strconv.Itoa(p.Errors),
			fmt.Sprintf("%.3f", p.P99Ms), fmt.Sprintf("%.1f", p.CPUPct), fmt.Sprintf("%.1f", p.MemMiB),
		})
	}
	w.Flush()
	return w.Error()
}

func resultsPath(dir, id, name string) string { return filepath.Join(dir, id, name) }
