package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/thewalkingtoast/dumpster/internal/model"
	"github.com/thewalkingtoast/dumpster/internal/rawproto"
)

func grpcClient(t *testing.T, a *App) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(a.Addrs().GRPC, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func TestGRPCDumpsRawMessageByPath(t *testing.T) {
	a := newTestApp(t)
	id := rent(t, a)
	cc := grpcClient(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	method := "/d" + strings.ReplaceAll(id, "-", "") + "/Anything"
	out := &rawproto.Message{}
	err := cc.Invoke(ctx, method,
		&rawproto.Message{Body: []byte("ping")},
		out,
		grpc.ForceCodec(rawproto.Codec{}),
	)
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if string(out.Body) != "ping" {
		t.Fatalf("echo = %q, want ping", out.Body)
	}

	recs := records(t, a, id)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.Kind != model.KindGRPC {
		t.Fatalf("kind = %q, want grpc", rec.Kind)
	}
	if len(rec.Events) != 1 || rec.Events[0].Text != "ping" {
		t.Fatalf("events = %+v", rec.Events)
	}
	// The payload arrived, so the request panel must say so: an empty body_bytes
	// reads as "nothing was sent", which is a lie the debugger cannot afford.
	if rec.Req.BodyBytes != 4 {
		t.Fatalf("body_bytes = %d, want 4", rec.Req.BodyBytes)
	}
	if rec.Req.BodyText != "ping" {
		t.Fatalf("body_text = %q, want ping", rec.Req.BodyText)
	}
	if !rec.Closed {
		t.Fatal("record should be closed when the RPC returns")
	}
}

func TestGRPCDumpsByMetadataHeader(t *testing.T) {
	a := newTestApp(t)
	id := rent(t, a)
	cc := grpcClient(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "x-dumpster-id", id)

	out := &rawproto.Message{}
	err := cc.Invoke(ctx, "/dumpster.Ingest/Anything",
		&rawproto.Message{Body: []byte("hi")}, out, grpc.ForceCodec(rawproto.Codec{}))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got := len(records(t, a, id)); got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}
}

func TestGRPCUnknownDumpster(t *testing.T) {
	a := newTestApp(t)
	cc := grpcClient(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cc.Invoke(ctx, "/d00000000000000700080000000000000/Any",
		&rawproto.Message{Body: []byte("x")}, &rawproto.Message{}, grpc.ForceCodec(rawproto.Codec{}))
	if err == nil {
		t.Fatal("expected NotFound")
	}
	if !strings.Contains(err.Error(), "unknown or expired") {
		t.Fatalf("err = %v", err)
	}
}

// An RPC is one record, so it must cost the same budget as one HTTP request.
// Without the gate, gRPC was a free lane around the per-address ingest limiter.
func TestGRPCIngestDrawsOnTheSameBudget(t *testing.T) {
	a := newTestApp(t, func(c *Config) { c.IngestPerMinute = 2 })
	id := rent(t, a)
	cc := grpcClient(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	method := "/d" + strings.ReplaceAll(id, "-", "") + "/Anything"

	invoke := func() error {
		return cc.Invoke(ctx, method,
			&rawproto.Message{Body: []byte("x")},
			&rawproto.Message{},
			grpc.ForceCodec(rawproto.Codec{}),
		)
	}
	for i := 0; i < 2; i++ {
		if err := invoke(); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	err := invoke()
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("third call error = %v, want ResourceExhausted", err)
	}
	if got := len(records(t, a, id)); got != 2 {
		t.Fatalf("records = %d, want 2 (the refused call must not be recorded)", got)
	}
}

// gRPC connections are long-lived too: the per-address connection cap must
// apply before the HTTP/2 session is accepted, like /ws and /sse.
func TestGRPCConnectionsAreCappedPerAddress(t *testing.T) {
	a := newTestApp(t, func(c *Config) { c.MaxConnsPerIP = 1 })
	id := rent(t, a)
	cc := grpcClient(t, a)
	method := "/d" + strings.ReplaceAll(id, "-", "") + "/Anything"
	invoke := func(ctx context.Context, body string) error {
		return cc.Invoke(ctx, method,
			&rawproto.Message{Body: []byte(body)},
			&rawproto.Message{},
			grpc.ForceCodec(rawproto.Codec{}),
		)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := invoke(ctx, "one"); err != nil {
		t.Fatalf("first grpc call: %v", err)
	}
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && a.conns.held("127.0.0.1") == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if held := a.conns.held("127.0.0.1"); held != 1 {
		t.Fatalf("held = %d after first grpc connection, want 1", held)
	}

	cc2 := grpcClient(t, a)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	err := cc2.Invoke(ctx2, method,
		&rawproto.Message{Body: []byte("two")},
		&rawproto.Message{},
		grpc.ForceCodec(rawproto.Codec{}),
	)
	if err == nil {
		t.Fatal("the over-cap grpc connection was accepted")
	}
	if held := a.conns.held("127.0.0.1"); held != 1 {
		t.Fatalf("held = %d after refused grpc conn, want 1", held)
	}
	if got := len(records(t, a, id)); got != 1 {
		t.Fatalf("records = %d, want 1 (refused connection must not be recorded)", got)
	}

	_ = cc.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && a.conns.held("127.0.0.1") != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if held := a.conns.held("127.0.0.1"); held != 0 {
		t.Fatalf("held = %d after closing the grpc client, want 0", held)
	}
}
