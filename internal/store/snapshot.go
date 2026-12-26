package store

import (
	"encoding/json"
	"sort"

	"github.com/thewalkingtoast/dumpster/internal/model"
)

// DumpsterSnapshot is one dumpster with everything needed to rebuild its entry:
// the dumpster itself, who rented it (for the per-address cap), the sequence
// counter, and the records oldest first.
type DumpsterSnapshot struct {
	Dumpster model.Dumpster `json:"dumpster"`
	Owner    string         `json:"owner,omitempty"`
	NextSeq  uint64         `json:"next_seq,omitempty"`
	Dropped  int            `json:"dropped,omitempty"`
	Records  []model.Record `json:"records,omitempty"`
}

// Export returns a deep-copied snapshot of every live dumpster, sorted by id.
// Expired dumpsters are left out: restoring them would only resurrect corpses.
func (s *Store) Export() []DumpsterSnapshot {
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()

	ids := make([]string, 0, len(s.dumps))
	for sid, e := range s.dumps {
		e.mu.Lock()
		live := e.dump.ExpiresAt.After(now)
		e.mu.Unlock()
		if live {
			ids = append(ids, sid)
		}
	}
	sort.Strings(ids)

	out := make([]DumpsterSnapshot, 0, len(ids))
	for _, sid := range ids {
		e := s.dumps[sid]
		e.mu.Lock()
		if !e.dump.ExpiresAt.After(now) {
			e.mu.Unlock()
			continue
		}
		snap := DumpsterSnapshot{
			Dumpster: e.dump,
			Owner:    e.owner,
			NextSeq:  e.nextSeq,
			Dropped:  e.dropped,
			Records:  make([]model.Record, len(e.records)),
		}
		for i, r := range e.records {
			snap.Records[i] = cloneRecord(r)
		}
		e.mu.Unlock()
		out = append(out, snap)
	}
	return out
}

// cloneRecord copies a record through JSON so the snapshot shares no maps or
// slices with the live store. The ingest path may still be appending events or
// patching a request while a snapshot is taken.
func cloneRecord(r *model.Record) model.Record {
	raw, err := json.Marshal(r)
	if err != nil {
		return *r
	}
	var out model.Record
	if err := json.Unmarshal(raw, &out); err != nil {
		return *r
	}
	return out
}

// Restore loads snapshots into the store and returns how many dumpsters were
// restored. Already-expired dumpsters and ids already present are skipped, and
// the current record/byte ceilings are applied so a snapshot from a more
// generous configuration cannot bypass them.
func (s *Store) Restore(snaps []DumpsterSnapshot) int {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	restored := 0
	for _, snap := range snaps {
		d := snap.Dumpster
		if d.ID == "" || !d.ExpiresAt.After(now) {
			continue
		}
		if _, exists := s.dumps[d.ID]; exists {
			continue
		}
		if s.limits.MaxDumpsters > 0 && len(s.dumps) >= s.limits.MaxDumpsters {
			break
		}
		d.CreatedAt = d.CreatedAt.UTC()
		d.ExpiresAt = d.ExpiresAt.UTC()

		recs := snap.Records
		if over := len(recs) - s.limits.MaxRecords; over > 0 {
			recs = recs[over:]
		}
		e := &entry{
			dump:    d,
			owner:   snap.Owner,
			nextSeq: snap.NextSeq,
			dropped: snap.Dropped,
		}
		for i := range recs {
			cp := cloneRecord(&recs[i])
			cp.NormalizeUTC()
			if cp.Events == nil {
				cp.Events = []model.Event{}
			}
			if cp.Seq > e.nextSeq {
				e.nextSeq = cp.Seq
			}
			e.records = append(e.records, &cp)
			e.bytes += recordSize(&cp)
		}
		if limit := s.limits.MaxBytesPerDumpster; limit > 0 {
			for e.bytes > int64(limit) && len(e.records) > 1 {
				drop := e.records[0]
				sz := recordSize(drop)
				e.records = e.records[1:]
				e.bytes -= sz
				e.dropped++
			}
		}
		s.dumps[d.ID] = e
		s.bytes += e.bytes
		restored++
	}
	return restored
}
