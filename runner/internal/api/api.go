// Package api serves the web UI and the runner's JSON/SSE API (AGENTS.md §5).
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"time"

	"github.com/dev-artistic/nosql-load-test/runner/internal/run"
)

func New(m *run.Manager, static fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(static))

	mux.HandleFunc("GET /api/env", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, m.Env())
	})

	mux.HandleFunc("GET /api/db", func(w http.ResponseWriter, r *http.Request) {
		st, err := m.DBStats(r.Context())
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	mux.HandleFunc("POST /api/clear", func(w http.ResponseWriter, r *http.Request) {
		if err := m.Clear(r.Context()); err != nil {
			if errors.Is(err, run.ErrBusy) {
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cleared": true, "method": "FLUSHDB ASYNC"})
	})

	mux.HandleFunc("GET /api/runs", func(w http.ResponseWriter, r *http.Request) {
		h, err := m.History()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		var active any
		if a := m.Active(); a != nil {
			active = a.ID
		}
		writeJSON(w, http.StatusOK, map[string]any{"active": active, "runs": h})
	})

	mux.HandleFunc("POST /api/runs", func(w http.ResponseWriter, r *http.Request) {
		var req run.Request
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		rn, err := m.Start(req)
		var v run.ValidationError
		switch {
		case errors.As(err, &v):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request", "fields": v})
		case errors.Is(err, run.ErrBusy):
			writeErr(w, http.StatusConflict, err.Error())
		case err != nil:
			writeErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSON(w, http.StatusAccepted, map[string]any{"run_id": rn.ID})
		}
	})

	mux.HandleFunc("GET /api/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if a := m.Active(); a != nil && a.ID == id {
			writeJSON(w, http.StatusOK, map[string]any{"run_id": id, "status": "running", "state": a.Snapshot()})
			return
		}
		b, err := m.Summary(id)
		if errors.Is(err, run.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "run not found")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})

	mux.HandleFunc("POST /api/runs/{id}/abort", func(w http.ResponseWriter, r *http.Request) {
		a := m.Active()
		if a == nil || a.ID != r.PathValue("id") {
			writeErr(w, http.StatusNotFound, "no such active run")
			return
		}
		a.Abort()
		writeJSON(w, http.StatusAccepted, map[string]any{"aborting": true})
	})

	mux.HandleFunc("GET /api/runs/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		a := m.Active()
		if a == nil || a.ID != id {
			// Finished (or unknown): send the stored summary once.
			b, err := m.Summary(id)
			if err != nil {
				writeErr(w, http.StatusNotFound, "run not found")
				return
			}
			sseHeaders(w)
			fmt.Fprintf(w, "event: summary\ndata: %s\n\n", compact(b))
			return
		}
		ch, st, final := a.Subscribe()
		sseHeaders(w)
		fl, _ := w.(http.Flusher)
		send := func(typ string, v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
			if fl != nil {
				fl.Flush()
			}
		}
		send("state", st)
		if final != nil {
			send("summary", final)
			return
		}
		defer a.Unsubscribe(ch)
		ping := time.NewTicker(15 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
				if fl != nil {
					fl.Flush()
				}
			case ev, ok := <-ch:
				if !ok {
					return
				}
				send(ev.Type, ev.Data)
			}
		}
	})

	return securityHeaders(mux)
}

func sseHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
}

func compact(b []byte) []byte {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	out, _ := json.Marshal(v)
	return out
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:")
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
