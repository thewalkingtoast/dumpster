package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/thewalkingtoast/dumpster/internal/store"
)

func TestMemorySnapshotSurvivesRestart(t *testing.T) {
	mr := miniredis.RunT(t)
	tweak := func(c *Config) {
		c.RedisURL = "redis://" + mr.Addr()
		c.MemoryToStoreOnStop = true
	}

	a := newTestApp(t, tweak)
	if _, ok := a.store.(*store.Store); !ok {
		t.Fatal("snapshot mode must keep the in-memory store primary")
	}
	id := rent(t, a)
	res, err := http.Post(a.BaseURL()+"/d/"+id+"/x", "text/plain", strings.NewReader("remember me"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	res.Body.Close()
	before := records(t, a, id)
	if len(before) != 1 {
		t.Fatalf("before restart: %d records, want 1", len(before))
	}
	original, ok := a.store.Get(id)
	if !ok {
		t.Fatal("dumpster missing before restart")
	}

	http.DefaultClient.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	b := newTestApp(t, tweak)
	after := records(t, b, id)
	if len(after) != 1 {
		t.Fatalf("after restart: %d records, want 1", len(after))
	}
	if after[0].Req == nil || after[0].Req.BodyText != "remember me" {
		t.Fatalf("restored record = %+v", after[0])
	}
	restored, ok := b.store.Get(id)
	if !ok {
		t.Fatal("restored dumpster is missing")
	}
	if !restored.ExpiresAt.Equal(original.ExpiresAt) {
		t.Fatalf("expires_at = %v, want %v", restored.ExpiresAt, original.ExpiresAt)
	}
}

func TestMemorySnapshotRequiresRedisURL(t *testing.T) {
	cfg := DefaultConfig()
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.GRPCAddr = "127.0.0.1:0"
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.MemoryToStoreOnStop = true
	if err := New(cfg).Start(); err == nil {
		t.Fatal("Start should fail when persistence is on without a redis url")
	}
}
