package store

import (
	"errors"
	"testing"
	"time"

	"github.com/thewalkingtoast/dumpster/internal/model"
)

func TestExportRestoreRoundTrip(t *testing.T) {
	src := New(Limits{MaxRecords: 10, MaxEvents: 5, MaxPerIP: 1}, time.Hour)
	d, err := src.Create("10.0.0.1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rec, err := src.Add(d.ID, &model.Record{
		Kind: model.KindHTTP,
		Req: &model.Request{
			Protocol:  "http",
			BodyText:  "hello",
			BodyBytes: 5,
		},
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := src.AppendEvent(d.ID, rec.Seq, model.Event{Type: "chunk", Text: "more"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	snaps := src.Export()
	if len(snaps) != 1 {
		t.Fatalf("Export = %d dumpsters, want 1", len(snaps))
	}

	dst := New(Limits{MaxRecords: 10, MaxEvents: 5, MaxPerIP: 1}, time.Hour)
	if n := dst.Restore(snaps); n != 1 {
		t.Fatalf("Restore = %d, want 1", n)
	}
	got, ok := dst.Get(d.ID)
	if !ok {
		t.Fatal("restored dumpster is missing")
	}
	if got.ID != d.ID || !got.ExpiresAt.Equal(d.ExpiresAt) {
		t.Fatalf("restored dumpster = %+v, want %+v", got, d)
	}
	recs, ok := dst.List(d.ID)
	if !ok || len(recs) != 1 {
		t.Fatalf("List = %d records, %v", len(recs), ok)
	}
	if recs[0].Req == nil || recs[0].Req.BodyText != "hello" || len(recs[0].Events) != 1 {
		t.Fatalf("restored record = %+v", recs[0])
	}

	next, err := dst.Add(d.ID, &model.Record{Kind: model.KindHTTP})
	if err != nil {
		t.Fatalf("Add after restore: %v", err)
	}
	if next.Seq != rec.Seq+1 {
		t.Fatalf("seq after restore = %d, want %d", next.Seq, rec.Seq+1)
	}

	// The owner from before the restart still counts against their allowance.
	if _, err := dst.Create("10.0.0.1"); !errors.Is(err, ErrFullPerIP) {
		t.Fatalf("Create after restore = %v, want ErrFullPerIP", err)
	}
}

func TestRestoreSkipsExpiredAndKeepsAccounting(t *testing.T) {
	dst := New(Limits{MaxRecords: 2, MaxBytes: 1 << 20}, time.Hour)
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	snaps := []DumpsterSnapshot{
		{
			Dumpster: model.Dumpster{ID: "expired", CreatedAt: past, ExpiresAt: past},
			Records:  []model.Record{{Seq: 1}},
		},
		{
			Dumpster: model.Dumpster{ID: "live", CreatedAt: past, ExpiresAt: future},
			NextSeq:  2,
			Records: []model.Record{
				{Seq: 1, Kind: model.KindHTTP},
				{Seq: 2, Kind: model.KindHTTP},
				{Seq: 3, Kind: model.KindHTTP},
			},
		},
	}
	if n := dst.Restore(snaps); n != 1 {
		t.Fatalf("Restore = %d, want 1", n)
	}
	if _, ok := dst.Get("expired"); ok {
		t.Fatal("expired snapshot was restored")
	}
	recs, ok := dst.List("live")
	if !ok || len(recs) != 2 {
		t.Fatalf("List = %d records, %v; want the two newest kept", len(recs), ok)
	}
	if recs[0].Seq != 3 || recs[1].Seq != 2 {
		t.Fatalf("restored seqs = %d, %d; want 3, 2", recs[0].Seq, recs[1].Seq)
	}
	if dst.bytes == 0 {
		t.Fatal("restored records were not accounted")
	}
	dst.DeleteExpired(time.Now().Add(2 * time.Hour))
	if dst.bytes != 0 {
		t.Fatalf("bytes after expiry = %d, want 0", dst.bytes)
	}
}

func TestExportSkipsExpired(t *testing.T) {
	s := New(Limits{}, 20*time.Millisecond)
	if _, err := s.Create("10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if snaps := s.Export(); len(snaps) != 0 {
		t.Fatalf("Export = %d expired dumpsters, want 0", len(snaps))
	}
}
