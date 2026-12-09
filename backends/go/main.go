// Go backend: Gin + valkey-go. Implements contract/openapi.yaml.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const (
	maxBodyBytes = 64 << 10
	countKey     = "items:count"
	opTimeout    = 5 * time.Second
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type itemResponse struct {
	ID        string `json:"id"`
	Data      any    `json:"data"`
	CreatedAt string `json:"created_at"`
	Source    string `json:"source"`
}

type createRequest struct {
	Data any `json:"data"`
}

type storedItem struct {
	ID        string `json:"id"`
	Data      any    `json:"data"`
	CreatedAt string `json:"created_at"`
}

// pool holds one valkey client per worker thread; each client uses exactly one TCP
// connection (PipelineMultiplex -1 → 2^0). AGENTS.md §7 rule 4.
type pool struct {
	clients []valkey.Client
	next    atomic.Uint64
}

func (p *pool) get() valkey.Client {
	return p.clients[p.next.Add(1)%uint64(len(p.clients))]
}

func newPool(addr string, n int) (*pool, error) {
	p := &pool{}
	for i := 0; i < n; i++ {
		c, err := valkey.NewClient(valkey.ClientOption{
			InitAddress:       []string{addr},
			DisableCache:      true,
			PipelineMultiplex: -1,
			DisableRetry:      true, // fail fast to 503 like the Rust and Express clients
		})
		if err != nil {
			return nil, err
		}
		p.clients = append(p.clients, c)
	}
	return p, nil
}

func errJSON(c *gin.Context, status int, msg string) {
	c.JSON(status, gin.H{"error": msg})
}

func main() {
	port := envOr("PORT", "8080")
	addr := envOr("VALKEY_ADDR", "127.0.0.1:6379")
	threads := 1
	if os.Getenv("BENCH_MODE") == "multi" {
		if n, err := strconv.Atoi(os.Getenv("BENCH_THREADS")); err == nil && n > 0 {
			threads = n
		}
	}
	// GOMAXPROCS is set by the runner through the environment (1 or N).

	p, err := newPool(addr, threads)
	if err != nil {
		log.Fatalf("valkey: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New() // no logger, no recovery: parity with the other backends

	r.GET("/health", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c, opTimeout)
		defer cancel()
		cl := p.get()
		if err := cl.Do(ctx, cl.B().Ping().Build()).Error(); err != nil {
			errJSON(c, http.StatusServiceUnavailable, "valkey unavailable")
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	r.POST("/items", func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
		var req createRequest
		dec := json.NewDecoder(c.Request.Body)
		if err := dec.Decode(&req); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				errJSON(c, http.StatusRequestEntityTooLarge, "body too large")
				return
			}
			errJSON(c, http.StatusBadRequest, "invalid JSON")
			return
		}
		if req.Data == nil {
			errJSON(c, http.StatusBadRequest, "missing data")
			return
		}
		id := uuid.NewString()
		doc, err := json.Marshal(storedItem{ID: id, Data: req.Data, CreatedAt: nowRFC3339()})
		if err != nil {
			errJSON(c, http.StatusBadRequest, "invalid data")
			return
		}
		cl := p.get()
		ctx, cancel := context.WithTimeout(c, opTimeout)
		defer cancel()
		res := cl.DoMulti(ctx,
			cl.B().Multi().Build(),
			cl.B().Set().Key("item:"+id).Value(string(doc)).Build(),
			cl.B().Incr().Key(countKey).Build(),
			cl.B().Exec().Build(),
		)
		for _, r := range res {
			if err := r.Error(); err != nil {
				errJSON(c, http.StatusServiceUnavailable, "valkey error")
				return
			}
		}
		execRes, err := res[3].ToArray()
		if err != nil || len(execRes) != 2 {
			errJSON(c, http.StatusServiceUnavailable, "valkey transaction failed")
			return
		}
		count, err := execRes[1].AsInt64()
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "valkey transaction failed")
			return
		}
		c.JSON(http.StatusCreated, gin.H{"id": id, "count": count})
	})

	r.GET("/items/count", func(c *gin.Context) {
		cl := p.get()
		ctx, cancel := context.WithTimeout(c, opTimeout)
		defer cancel()
		n, err := cl.Do(ctx, cl.B().Get().Key(countKey).Build()).AsInt64()
		if err != nil && !valkey.IsValkeyNil(err) {
			errJSON(c, http.StatusServiceUnavailable, "valkey error")
			return
		}
		c.JSON(http.StatusOK, gin.H{"count": n})
	})

	r.GET("/items/:id", func(c *gin.Context) {
		id := c.Param("id")
		if !uuidRe.MatchString(id) {
			errJSON(c, http.StatusBadRequest, "malformed id")
			return
		}
		cl := p.get()
		ctx, cancel := context.WithTimeout(c, opTimeout)
		defer cancel()
		raw, err := cl.Do(ctx, cl.B().Get().Key("item:"+id).Build()).ToString()
		if valkey.IsValkeyNil(err) {
			// Miss: mock built for this request. Never on error.
			c.Header("X-Data-Source", "mock")
			c.JSON(http.StatusOK, itemResponse{
				ID: id, Data: map[string]any{"mock": true}, CreatedAt: nowRFC3339(), Source: "mock",
			})
			return
		}
		if err != nil {
			errJSON(c, http.StatusServiceUnavailable, "valkey error")
			return
		}
		var it storedItem
		if err := json.Unmarshal([]byte(raw), &it); err != nil {
			errJSON(c, http.StatusServiceUnavailable, "corrupt item")
			return
		}
		c.Header("X-Data-Source", "db")
		c.JSON(http.StatusOK, itemResponse{ID: it.ID, Data: it.Data, CreatedAt: it.CreatedAt, Source: "db"})
	})

	srv := &http.Server{Addr: ":" + port, Handler: r, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("go backend listening on :%s mode=%s threads=%d", port, envOr("BENCH_MODE", "single"), threads)
	log.Fatal(srv.ListenAndServe())
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
