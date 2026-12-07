// Package store is the runner's own (unmeasured) access to Valkey: stats, id sampling,
// warm-up cleanup and Clear.
package store

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/valkey-io/valkey-go"
)

const CountKey = "items:count"

type Store struct{ c valkey.Client }

func Open(addr string) (*Store, error) {
	c, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{addr}, DisableCache: true, PipelineMultiplex: -1,
	})
	if err != nil {
		return nil, err
	}
	return &Store{c: c}, nil
}

func (s *Store) Close() { s.c.Close() }

// Stats is a Valkey snapshot used for before/after deltas.
type Stats struct {
	Version           string `json:"version"`
	CommandsProcessed int64  `json:"commands_processed"`
	UsedMemory        int64  `json:"used_memory"`
	ConnectedClients  int64  `json:"connected_clients"`
	Keys              int64  `json:"keys"`      // DBSIZE (includes items:count)
	ItemKeys          int64  `json:"item_keys"` // Keys minus the counter key
	ItemsCount        int64  `json:"items_count"`
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	info, err := s.c.Do(ctx, s.c.B().Info().Build()).ToString()
	if err != nil {
		return st, err
	}
	kv := map[string]string{}
	for _, line := range strings.Split(info, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			kv[k] = v
		}
	}
	st.Version = kv["valkey_version"]
	if st.Version == "" {
		st.Version = kv["redis_version"]
	}
	st.CommandsProcessed, _ = strconv.ParseInt(kv["total_commands_processed"], 10, 64)
	st.UsedMemory, _ = strconv.ParseInt(kv["used_memory"], 10, 64)
	st.ConnectedClients, _ = strconv.ParseInt(kv["connected_clients"], 10, 64)
	if st.Keys, err = s.c.Do(ctx, s.c.B().Dbsize().Build()).AsInt64(); err != nil {
		return st, err
	}
	st.ItemKeys = st.Keys
	st.ItemsCount, err = s.c.Do(ctx, s.c.B().Get().Key(CountKey).Build()).AsInt64()
	if valkey.IsValkeyNil(err) {
		return st, nil
	}
	if err == nil {
		st.ItemKeys--
	}
	return st, err
}

// SampleIDs returns up to max existing item ids via SCAN (not measured).
func (s *Store) SampleIDs(ctx context.Context, max int) ([]string, error) {
	var ids []string
	var cursor uint64
	for {
		e, err := s.c.Do(ctx, s.c.B().Scan().Cursor(cursor).Match("item:*").Count(1000).Build()).AsScanEntry()
		if err != nil {
			return ids, err
		}
		for _, k := range e.Elements {
			ids = append(ids, strings.TrimPrefix(k, "item:"))
			if len(ids) >= max {
				return ids, nil
			}
		}
		if cursor = e.Cursor; cursor == 0 {
			return ids, nil
		}
	}
}

// RemoveItems unlinks the given items and decrements the counter by the number actually
// removed. Used to undo warm-up writes so only the user's requested writes remain.
func (s *Store) RemoveItems(ctx context.Context, ids []string) (int64, error) {
	var removed int64
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		keys := make([]string, 0, end-start)
		for _, id := range ids[start:end] {
			keys = append(keys, "item:"+id)
		}
		n, err := s.c.Do(ctx, s.c.B().Unlink().Key(keys...).Build()).AsInt64()
		if err != nil {
			return removed, err
		}
		removed += n
	}
	if removed > 0 {
		if err := s.c.Do(ctx, s.c.B().Decrby().Key(CountKey).Decrement(removed).Build()).Error(); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// Clear empties the database by unlinking every key (FLUSHDB ASYNC): memory is reclaimed
// lazily in the background, nothing is overwritten.
func (s *Store) Clear(ctx context.Context) error {
	return s.c.Do(ctx, s.c.B().Flushdb().Async().Build()).Error()
}

// WaitReady polls PING until Valkey answers or the timeout passes.
func WaitReady(addr string, timeout time.Duration) (*Store, error) {
	deadline := time.Now().Add(timeout)
	for {
		s, err := Open(addr)
		if err == nil {
			if err = s.c.Do(context.Background(), s.c.B().Ping().Build()).Error(); err == nil {
				return s, nil
			}
			s.Close()
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
