// Command runner serves the load-test web UI, starts Valkey, and runs backends under limits.
//
//	runner                         start the service
//	runner pin-exec CPUS -- CMD..  internal: pin to CPUS (e.g. "2,3") and exec CMD
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dev-artistic/nosql-load-test/runner/internal/api"
	"github.com/dev-artistic/nosql-load-test/runner/internal/limits"
	"github.com/dev-artistic/nosql-load-test/runner/internal/run"
	"github.com/dev-artistic/nosql-load-test/runner/internal/store"
	"github.com/dev-artistic/nosql-load-test/runner/internal/sysinfo"
	"github.com/dev-artistic/nosql-load-test/runner/web"
	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "pin-exec" {
		pinExec(os.Args[2:])
		return
	}
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("runner: ")
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}

func pinExec(args []string) {
	if len(args) < 3 || args[1] != "--" {
		fmt.Fprintln(os.Stderr, "usage: runner pin-exec CPUS -- CMD [ARGS...]")
		os.Exit(2)
	}
	cpus, err := sysinfo.ParseCPUList(args[0])
	if err == nil {
		err = sysinfo.PinExec(cpus, args[2:], os.Environ())
	}
	fmt.Fprintln(os.Stderr, "pin-exec:", err)
	os.Exit(127)
}

func serve() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	listen := envOr("LISTEN_ADDR", ":8000")
	resultsDir := envOr("RESULTS_DIR", "/results")
	backendPort := envInt("BACKEND_PORT", 8080)
	alloc, err := sysinfo.Detect(envInt("LOADGEN_CORES", 0))
	if err != nil {
		return err
	}
	// Must happen before any child is started: cgroup mode moves our processes.
	lim, limNote := limits.New(self)
	log.Printf("limits mode: %s %s", lim.Mode(), limNote)
	if alloc.Isolated {
		if err := sysinfo.PinAllThreads(alloc.RunnerCPUs); err != nil {
			log.Printf("warning: could not pin runner: %v", err)
		}
	}

	// Valkey.
	valkeyAddr := os.Getenv("VALKEY_ADDR")
	var valkeyCmd *exec.Cmd
	if valkeyAddr == "" {
		port := envInt("VALKEY_PORT", 6379)
		valkeyAddr = fmt.Sprintf("127.0.0.1:%d", port)
		valkeyCmd = exec.Command(self, "pin-exec", sysinfo.CPUList(alloc.ValkeyCPUs), "--",
			envOr("VALKEY_SERVER", "valkey-server"),
			"--port", strconv.Itoa(port), "--bind", "127.0.0.1", "--protected-mode", "yes",
			"--save", "", "--appendonly", "no", "--io-threads", "1", "--maxclients", "1024",
			"--loglevel", "warning")
		valkeyCmd.Stdout, valkeyCmd.Stderr = os.Stderr, os.Stderr
		valkeyCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := valkeyCmd.Start(); err != nil {
			return fmt.Errorf("start valkey: %w", err)
		}
		defer func() { _ = syscall.Kill(-valkeyCmd.Process.Pid, syscall.SIGTERM) }()
	}
	db, err := store.WaitReady(valkeyAddr, 15*time.Second)
	if err != nil {
		return fmt.Errorf("valkey not ready at %s: %w", valkeyAddr, err)
	}
	defer db.Close()

	backends := map[string]*run.Backend{
		"go":      backendFromEnv("go", "Go (Gin + valkey-go)", "/opt/bench/go/server", ""),
		"rust":    backendFromEnv("rust", "Rust (Axum + redis)", "/opt/bench/rust/server", ""),
		"express": backendFromEnv("express", "Express (Node.js + iovalkey)", "node /opt/bench/express/server.js", "/opt/bench/express"),
	}

	versions := map[string]string{"runner_go": runtime.Version()}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "VERSION_") {
			versions[strings.ToLower(strings.TrimPrefix(k, "VERSION_"))] = v
		}
	}
	if st, err := db.Stats(context.Background()); err == nil {
		versions["valkey_server"] = st.Version
	}
	var uts unix.Utsname
	_ = unix.Uname(&uts)
	host, _ := os.Hostname()
	fractional := lim.Mode() == limits.ModeCgroup
	env := &run.EnvInfo{
		Allocation: alloc, LimitsMode: lim.Mode(), LimitsNote: limNote,
		MaxCPULimit: alloc.MaxCPULimit(fractional), MaxMemMiB: alloc.MaxMemMiB(), Fractional: fractional,
		Backends: []*run.Backend{backends["go"], backends["rust"], backends["express"]},
		Versions: versions, GitSHA: envOr("GIT_SHA", "unknown"), Hostname: host,
		Kernel: unix.ByteSliceToString(uts.Release[:]),
		Limits: map[string]any{
			"max_ops": run.MaxOps, "max_concurrency": run.MaxConcurrency, "payload_bytes": []int{256, 4096, 16384},
		},
	}

	m := run.NewManager(run.Config{
		Backends: backends, BackendPort: backendPort, ValkeyAddr: valkeyAddr,
		ResultsDir: resultsDir, SelfExe: self, LogFile: os.Stderr,
	}, env, lim, alloc, db)

	static, err := fs.Sub(web.FS, "static")
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: api.New(m, static), ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		if a := m.Active(); a != nil {
			a.Abort()
			for i := 0; i < 100 && m.Active() != nil; i++ {
				time.Sleep(50 * time.Millisecond)
			}
		}
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	log.Printf("cpus allowed=%v valkey=%v runner=%v backend=%v; alloc %.2f cpus, %d MiB; max cpu_limit %g, max mem %d MiB",
		alloc.AllowedCPUs, alloc.ValkeyCPUs, alloc.RunnerCPUs, alloc.BackendCPUs,
		alloc.AllocCPUs, alloc.AllocMemBytes>>20, env.MaxCPULimit, env.MaxMemMiB)
	for _, w := range alloc.Warnings {
		log.Printf("warning: %s", w)
	}
	log.Printf("listening on %s (UI: http://localhost:%s)", listen, listen[strings.LastIndex(listen, ":")+1:])
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// backendFromEnv reads BACKEND_<NAME>_CMD / BACKEND_<NAME>_DIR, with image defaults.
func backendFromEnv(name, label, defCmd, defDir string) *run.Backend {
	up := strings.ToUpper(name)
	argv := strings.Fields(envOr("BACKEND_"+up+"_CMD", defCmd))
	dir := envOr("BACKEND_"+up+"_DIR", defDir)
	b := &run.Backend{Name: name, Label: label, Argv: argv, Dir: dir}

	// The artifact is the binary, or the app directory for interpreted backends.
	target := argv[0]
	if dir != "" {
		target = dir
	}
	if !filepath.IsAbs(target) {
		if p, err := exec.LookPath(target); err == nil {
			target = p
		}
	}
	b.ArtifactPath = target
	b.ArtifactBytes = sizeOf(target)
	_, err := exec.LookPath(argv[0])
	b.Available = err == nil && b.ArtifactBytes > 0
	if len(argv) > 1 && dir != "" { // e.g. "node server.js": the script must exist too
		script := argv[len(argv)-1]
		if !filepath.IsAbs(script) {
			script = filepath.Join(dir, script)
		}
		if _, err := os.Stat(script); err != nil {
			b.Available = false
		}
	}
	return b
}

func sizeOf(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if !st.IsDir() {
		return st.Size()
	}
	var n int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}
