// Black-box conformance tests for contract/openapi.yaml.
//
// The harness starts its own valkey-server (no persistence, random port) and the backend under
// test, so it can also kill Valkey to verify the 503-not-mock rule.
//
//	BACKEND_CMD   shell command that starts the backend (required), e.g. "./bin/go-server"
//	BACKEND_DIR   working directory for BACKEND_CMD (optional)
//	BENCH_MODE    single | multi (default single)
//	BENCH_THREADS threads in multi mode (default 2)
//	VALKEY_SERVER valkey-server binary (default "valkey-server")
//
// Run: go test -count=1 -v ./...
package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	baseURL   string
	valkeyCmd *exec.Cmd
	client    = &http.Client{Timeout: 15 * time.Second}
	uuidRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func TestMain(m *testing.M) {
	cmdline := os.Getenv("BACKEND_CMD")
	if cmdline == "" {
		fmt.Fprintln(os.Stderr, "BACKEND_CMD is required")
		os.Exit(2)
	}
	vPort, bPort := freePort(), freePort()

	valkeyBin := envOr("VALKEY_SERVER", "valkey-server")
	valkeyCmd = exec.Command(valkeyBin, "--port", fmt.Sprint(vPort), "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no")
	valkeyCmd.Stderr = os.Stderr
	if err := valkeyCmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start valkey:", err)
		os.Exit(2)
	}
	waitTCP(fmt.Sprintf("127.0.0.1:%d", vPort))

	mode := envOr("BENCH_MODE", "single")
	backend := exec.Command("sh", "-c", "exec "+cmdline)
	backend.Dir = os.Getenv("BACKEND_DIR")
	backend.Env = append(os.Environ(),
		fmt.Sprintf("PORT=%d", bPort),
		fmt.Sprintf("VALKEY_ADDR=127.0.0.1:%d", vPort),
		"BENCH_MODE="+mode,
		"BENCH_THREADS="+envOr("BENCH_THREADS", "2"),
	)
	backend.Stdout, backend.Stderr = os.Stderr, os.Stderr
	backend.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := backend.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start backend:", err)
		valkeyCmd.Process.Kill()
		os.Exit(2)
	}
	baseURL = fmt.Sprintf("http://127.0.0.1:%d", bPort)

	code := 2
	if waitHealthy(20 * time.Second) {
		code = m.Run()
	} else {
		fmt.Fprintln(os.Stderr, "backend never became healthy")
	}
	syscall.Kill(-backend.Process.Pid, syscall.SIGKILL)
	backend.Wait()
	if valkeyCmd.ProcessState == nil {
		valkeyCmd.Process.Kill()
		valkeyCmd.Wait()
	}
	os.Exit(code)
}

// ---------------------------------------------------------------------------- tests

func TestHealth(t *testing.T) {
	st, body, _ := do(t, "GET", "/health", nil)
	expect(t, st, 200)
	if body["status"] != "ok" {
		t.Fatalf("status field = %v", body["status"])
	}
}

func TestCreateCountAndRead(t *testing.T) {
	before := count(t)

	data := map[string]any{"name": "widget", "n": 42.0, "tags": []any{"a", "b"}}
	st, body, _ := do(t, "POST", "/items", map[string]any{"data": data})
	expect(t, st, 201)
	id, _ := body["id"].(string)
	if !uuidRe.MatchString(id) || id[14] != '4' {
		t.Fatalf("id %q is not a UUID v4", id)
	}
	if got := body["count"].(float64); int(got) != before+1 {
		t.Fatalf("count in create response = %v, want %d", got, before+1)
	}
	if c := count(t); c != before+1 {
		t.Fatalf("/items/count = %d, want %d", c, before+1)
	}

	st, item, hdr := do(t, "GET", "/items/"+id, nil)
	expect(t, st, 200)
	if hdr.Get("X-Data-Source") != "db" || item["source"] != "db" {
		t.Fatalf("hit: X-Data-Source=%q source=%v", hdr.Get("X-Data-Source"), item["source"])
	}
	if item["id"] != id {
		t.Fatalf("hit: id = %v", item["id"])
	}
	if !jsonEqual(item["data"], data) {
		t.Fatalf("hit: data = %v, want %v", item["data"], data)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(item["created_at"])); err != nil {
		t.Fatalf("hit: created_at %v not RFC 3339", item["created_at"])
	}
}

func TestMissReturnsMock(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000001"
	st, item, hdr := do(t, "GET", "/items/"+id, nil)
	expect(t, st, 200)
	if hdr.Get("X-Data-Source") != "mock" || item["source"] != "mock" {
		t.Fatalf("miss: X-Data-Source=%q source=%v", hdr.Get("X-Data-Source"), item["source"])
	}
	if item["id"] != id {
		t.Fatalf("miss: id = %v", item["id"])
	}
	if !jsonEqual(item["data"], map[string]any{"mock": true}) {
		t.Fatalf("miss: data = %v", item["data"])
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(item["created_at"])); err != nil {
		t.Fatalf("miss: created_at %v not RFC 3339", item["created_at"])
	}
}

func TestBadRequests(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"malformed id", "GET", "/items/not-a-uuid", "", 400},
		{"invalid json", "POST", "/items", "{nope", 400},
		{"missing data", "POST", "/items", `{"other":1}`, 400},
		{"null data", "POST", "/items", `{"data":null}`, 400},
		{"too large", "POST", "/items", `{"data":"` + strings.Repeat("x", 70*1024) + `"}`, 413},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := count(t)
			st, body := raw(t, tc.method, tc.path, tc.body)
			expect(t, st, tc.want)
			var e map[string]any
			if json.Unmarshal(body, &e) != nil || e["error"] == nil {
				t.Fatalf("error body = %q, want {\"error\":...}", body)
			}
			if c := count(t); c != before {
				t.Fatalf("count changed on rejected request: %d → %d", before, c)
			}
		})
	}
}

func TestConcurrentCreatesAreCounted(t *testing.T) {
	const n = 200
	before := count(t)
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, _ := raw(t, "POST", "/items", fmt.Sprintf(`{"data":{"i":%d}}`, i))
			if st != 201 {
				errs <- fmt.Errorf("create %d: status %d", i, st)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if c := count(t); c != before+n {
		t.Fatalf("count = %d, want %d", c, before+n)
	}
}

// Must run last: kills Valkey.
func TestZZValkeyDownGives503NotMock(t *testing.T) {
	valkeyCmd.Process.Kill()
	valkeyCmd.Wait()
	time.Sleep(200 * time.Millisecond)

	for _, p := range []struct{ method, path, body string }{
		{"GET", "/items/00000000-0000-4000-8000-000000000002", ""},
		{"POST", "/items", `{"data":1}`},
		{"GET", "/items/count", ""},
		{"GET", "/health", ""},
	} {
		st, body := raw(t, p.method, p.path, p.body)
		if st != 503 {
			t.Errorf("%s %s with Valkey down: status %d body %q, want 503", p.method, p.path, st, body)
		}
		if bytes.Contains(body, []byte(`"mock"`)) {
			t.Errorf("%s %s returned a mock on error", p.method, p.path)
		}
	}
}

// ---------------------------------------------------------------------------- helpers

func expect(t *testing.T, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
}

func count(t *testing.T) int {
	t.Helper()
	st, body, _ := do(t, "GET", "/items/count", nil)
	expect(t, st, 200)
	return int(body["count"].(float64))
}

func do(t *testing.T, method, path string, payload any) (int, map[string]any, http.Header) {
	t.Helper()
	var rd io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, baseURL+path, rd)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	if len(b) > 0 && json.Unmarshal(b, &out) != nil {
		t.Fatalf("%s %s: non-JSON body %q", method, path, b)
	}
	if ct := resp.Header.Get("Content-Type"); len(b) > 0 && !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s %s: Content-Type %q", method, path, ct)
	}
	return resp.StatusCode, out, resp.Header
}

func raw(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, baseURL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

func waitHealthy(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func waitTCP(addr string) {
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
