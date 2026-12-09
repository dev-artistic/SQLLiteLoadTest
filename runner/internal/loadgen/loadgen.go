// Package loadgen executes a fixed list of write/read operations against a backend with N
// concurrent HTTP/1.1 keep-alive clients and records every operation.
package loadgen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"

	"sync"
	"sync/atomic"
	"time"
)

type Kind uint8

const (
	Write Kind = iota
	Read
)

type Outcome uint8

const (
	NotRun  Outcome = iota // aborted before execution
	OK                     // write 201
	Hit                    // read 200 from db
	Mock                   // read 200 mock (miss)
	Error                  // any other status or transport error
	Timeout                // client timeout
)

// Record is one executed operation. Offsets are relative to the phase start.
type Record struct {
	StartUs uint32
	LatUs   uint32
	Kind    Kind
	Outcome Outcome
	Status  uint16
}

// Pool is the set of ids reads may hit. Safe for concurrent use.
type Pool struct {
	mu  sync.RWMutex
	ids []string
}

func NewPool(ids []string) *Pool { return &Pool{ids: ids} }

func (p *Pool) Add(id string) { p.mu.Lock(); p.ids = append(p.ids, id); p.mu.Unlock() }
func (p *Pool) Len() int      { p.mu.RLock(); defer p.mu.RUnlock(); return len(p.ids) }
func (p *Pool) pick(r *rand.Rand) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.ids) == 0 {
		return "", false
	}
	return p.ids[r.IntN(len(p.ids))], true
}

// Plan is the operation list for one phase.
type Plan struct {
	Writes, Reads int
	HitPct        float64 // 0..100: share of reads that use an existing id
	Concurrency   int
	PayloadBytes  int
	Seed          uint64
}

// Result of a phase.
type Result struct {
	Records    []Record
	Started    time.Time
	Elapsed    time.Duration
	WrittenIDs []string
}

// Progress is read by the caller while a phase runs.
type Progress struct {
	Done atomic.Int64
}

// Run executes the plan. pool provides ids for hit reads; successful writes are added to it
// when addWrites is true. Cancelling ctx stops new operations (remaining ones stay NotRun).
func Run(ctx context.Context, baseURL string, p Plan, pool *Pool, addWrites bool, prog *Progress) Result {
	total := p.Writes + p.Reads
	rng := rand.New(rand.NewPCG(p.Seed, p.Seed^0x9e3779b97f4a7c15))
	kinds := make([]Kind, total)
	for i := p.Writes; i < total; i++ {
		kinds[i] = Read
	}
	rng.Shuffle(total, func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })

	body := writeBody(p.PayloadBytes, rng)
	conc := max(1, p.Concurrency)
	tr := &http.Transport{
		MaxIdleConns: conc, MaxIdleConnsPerHost: conc, MaxConnsPerHost: conc,
		IdleConnTimeout: 90 * time.Second, DisableCompression: true,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	res := Result{Records: make([]Record, total)}
	var mu sync.Mutex // guards res.WrittenIDs
	var next atomic.Int64
	res.Started = time.Now()
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(p.Seed+uint64(w)+1, uint64(w)*0x2545f4914f6cdd1d))
			for {
				i := int(next.Add(1) - 1)
				if i >= total || ctx.Err() != nil {
					return
				}
				rec := &res.Records[i]
				rec.Kind = kinds[i]
				start := time.Now()
				rec.StartUs = uint32(start.Sub(res.Started) / time.Microsecond)
				var id string
				if rec.Kind == Write {
					id, rec.Status, rec.Outcome = doWrite(ctx, client, baseURL, body)
				} else {
					rid, ok := "", false
					if r.Float64()*100 < p.HitPct {
						rid, ok = pool.pick(r)
					}
					if !ok {
						rid = randomUUID(r)
					}
					rec.Status, rec.Outcome = doRead(ctx, client, baseURL, rid)
				}
				rec.LatUs = uint32(time.Since(start) / time.Microsecond)
				if id != "" {
					if addWrites {
						pool.Add(id)
					}
					mu.Lock()
					res.WrittenIDs = append(res.WrittenIDs, id)
					mu.Unlock()
				}
				prog.Done.Add(1)
			}
		}(w)
	}
	wg.Wait()
	res.Elapsed = time.Since(res.Started)
	return res
}

func doWrite(ctx context.Context, c *http.Client, base string, body []byte) (string, uint16, Outcome) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/items", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, classify(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", uint16(resp.StatusCode), classify(err)
	}
	if resp.StatusCode != http.StatusCreated {
		return "", uint16(resp.StatusCode), Error
	}
	var out struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(b, &out) != nil || out.ID == "" {
		return "", uint16(resp.StatusCode), Error
	}
	return out.ID, uint16(resp.StatusCode), OK
}

func doRead(ctx context.Context, c *http.Client, base, id string) (uint16, Outcome) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/items/"+id, nil)
	resp, err := c.Do(req)
	if err != nil {
		return 0, classify(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return uint16(resp.StatusCode), classify(err)
	}
	if resp.StatusCode != http.StatusOK {
		return uint16(resp.StatusCode), Error
	}
	switch resp.Header.Get("X-Data-Source") {
	case "db":
		return 200, Hit
	case "mock":
		return 200, Mock
	}
	return 200, Error
}

func classify(err error) Outcome {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return Timeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Timeout
	}
	return Error
}

// writeBody builds `{"data":{"payload":"..."}}` whose total size is payloadBytes.
func writeBody(payloadBytes int, r *rand.Rand) []byte {
	const prefix, suffix = `{"data":{"payload":"`, `"}}`
	n := max(1, payloadBytes-len(prefix)-len(suffix))
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 0, payloadBytes)
	b = append(b, prefix...)
	for i := 0; i < n; i++ {
		b = append(b, alphabet[r.IntN(len(alphabet))])
	}
	return append(b, suffix...)
}

func randomUUID(r *rand.Rand) string {
	var b [16]byte
	for i := 0; i < 16; i += 8 {
		v := r.Uint64()
		for j := 0; j < 8; j++ {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
