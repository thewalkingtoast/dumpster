package redisstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/thewalkingtoast/dumpster/internal/store"
)

// SnapshotOptions configures a Snapshotter.
type SnapshotOptions struct {
	URL    string // redis://host:port/db
	Prefix string // defaults to "dumpster:"
}

// Snapshotter persists an in-memory store to one Redis hash, so the app can
// keep memory as its primary backend and still survive a container restart.
// The hash is replaced atomically on save; values expire with the last
// dumpster in the snapshot.
type Snapshotter struct {
	rdb *redis.Client
	key string
}

// NewSnapshotter dials Redis and verifies it answers.
func NewSnapshotter(ctx context.Context, opts SnapshotOptions) (*Snapshotter, error) {
	if opts.Prefix == "" {
		opts.Prefix = "dumpster:"
	}
	clientOpts, err := redis.ParseURL(opts.URL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	client := redis.NewClient(clientOpts)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return &Snapshotter{rdb: client, key: opts.Prefix + "memory"}, nil
}

// Key reports the Redis hash the snapshot lives under.
func (s *Snapshotter) Key() string { return s.key }

// Save replaces the snapshot with snaps. One transaction deletes the old hash
// and writes the new fields, so a crash mid-save cannot leave a half-snapshot
// in place of the previous one.
func (s *Snapshotter) Save(ctx context.Context, snaps []store.DumpsterSnapshot) error {
	if len(snaps) == 0 {
		return s.rdb.Del(ctx, s.key).Err()
	}
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, s.key)
	var maxExpiry time.Time
	for _, snap := range snaps {
		blob, err := json.Marshal(snap)
		if err != nil {
			return fmt.Errorf("marshal dumpster %s: %w", snap.Dumpster.ID, err)
		}
		pipe.HSet(ctx, s.key, snap.Dumpster.ID, blob)
		if snap.Dumpster.ExpiresAt.After(maxExpiry) {
			maxExpiry = snap.Dumpster.ExpiresAt
		}
	}
	if !maxExpiry.IsZero() {
		pipe.PExpireAt(ctx, s.key, maxExpiry)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("write memory snapshot: %w", err)
	}
	return nil
}

// Load returns every dumpster in the snapshot, sorted by id. An absent key is
// an empty snapshot, not an error.
func (s *Snapshotter) Load(ctx context.Context) ([]store.DumpsterSnapshot, error) {
	fields, err := s.rdb.HGetAll(ctx, s.key).Result()
	if err != nil {
		return nil, fmt.Errorf("read memory snapshot: %w", err)
	}
	if len(fields) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(fields))
	for id := range fields {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]store.DumpsterSnapshot, 0, len(ids))
	for _, id := range ids {
		var snap store.DumpsterSnapshot
		if err := json.Unmarshal([]byte(fields[id]), &snap); err != nil {
			return nil, fmt.Errorf("decode dumpster %s: %w", id, err)
		}
		if snap.Dumpster.ID == "" {
			snap.Dumpster.ID = id
		}
		out = append(out, snap)
	}
	return out, nil
}

// Close releases the Redis connection.
func (s *Snapshotter) Close() error { return s.rdb.Close() }
