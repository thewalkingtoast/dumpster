package redisstore

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/thewalkingtoast/dumpster/internal/model"
	"github.com/thewalkingtoast/dumpster/internal/store"
)

func newSnapshotter(t *testing.T) (*Snapshotter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	s, err := NewSnapshotter(context.Background(), SnapshotOptions{URL: "redis://" + mr.Addr()})
	if err != nil {
		t.Fatalf("NewSnapshotter: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, mr
}

func TestSnapshotterSaveLoadRoundTrip(t *testing.T) {
	s, _ := newSnapshotter(t)
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	snaps := []store.DumpsterSnapshot{
		{
			Dumpster: model.Dumpster{ID: "one", CreatedAt: expires.Add(-time.Hour), ExpiresAt: expires},
			Owner:    "10.0.0.1",
			NextSeq:  2,
			Records: []model.Record{{
				Seq:  2,
				Kind: model.KindHTTP,
				Req:  &model.Request{Protocol: "http", BodyText: "hello", BodyBytes: 5},
			}},
		},
		{
			Dumpster: model.Dumpster{ID: "two", CreatedAt: expires.Add(-time.Hour), ExpiresAt: expires},
		},
	}
	if err := s.Save(context.Background(), snaps); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 2 || got[0].Dumpster.ID != "one" || got[1].Dumpster.ID != "two" {
		t.Fatalf("Load = %+v", got)
	}
	if got[0].Owner != "10.0.0.1" || got[0].NextSeq != 2 || len(got[0].Records) != 1 {
		t.Fatalf("first snapshot = %+v", got[0])
	}
	if got[0].Records[0].Req == nil || got[0].Records[0].Req.BodyText != "hello" {
		t.Fatalf("record = %+v", got[0].Records[0])
	}
	if !got[0].Dumpster.ExpiresAt.Equal(snaps[0].Dumpster.ExpiresAt) {
		t.Fatalf("expires = %v, want %v", got[0].Dumpster.ExpiresAt, snaps[0].Dumpster.ExpiresAt)
	}
}

func TestSnapshotterSaveReplacesOldDumpsters(t *testing.T) {
	s, _ := newSnapshotter(t)
	future := time.Now().Add(time.Hour)
	first := []store.DumpsterSnapshot{{Dumpster: model.Dumpster{ID: "old", ExpiresAt: future}}}
	if err := s.Save(context.Background(), first); err != nil {
		t.Fatalf("Save 1: %v", err)
	}
	second := []store.DumpsterSnapshot{{Dumpster: model.Dumpster{ID: "new", ExpiresAt: future}}}
	if err := s.Save(context.Background(), second); err != nil {
		t.Fatalf("Save 2: %v", err)
	}
	got, err := s.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 1 || got[0].Dumpster.ID != "new" {
		t.Fatalf("Load after replace = %+v", got)
	}
	if err := s.Save(context.Background(), nil); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	got, err = s.Load(context.Background())
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Load after empty = %d dumpsters, want 0", len(got))
	}
}

func TestSnapshotterLoadWithoutKeyIsEmpty(t *testing.T) {
	s, _ := newSnapshotter(t)
	got, err := s.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Load = %d dumpsters, want 0", len(got))
	}
}
