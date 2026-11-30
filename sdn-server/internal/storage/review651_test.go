package storage

// Third review of stack #651 (unlimited SQL visibility) and stack #848 (no
// silent truncation): the setting that decides a stream store's visibility,
// the answer to a statement naming a relation the store does not have, and
// QueryAll's truncation report.

import (
	"errors"
	"testing"
	"time"
)

func TestFormat4RawStreamNoRelationIsAnError(t *testing.T) {
	onFormat4Engine(t, func(t *testing.T) {
		s := openFormat4ForTest(t, t.TempDir())
		defer s.Close()
		st, err := s.QueryRawStream("SELECT _data FROM CAT")
		if err != nil || st == nil || st.Rows != 0 {
			t.Fatalf("a registered standard with no records: stream=%v err=%v", st, err)
		}
		for _, q := range []string{"SELECT _data FROM QQQ", "SELECT COUNT(*) FROM OMMM", `SELECT _data FROM "OMM@no-such-source"`} {
			st, err := s.QueryRawStream(q)
			if !errors.Is(err, ErrNoSQLRelation) {
				t.Fatalf("%s: want ErrNoSQLRelation, got stream=%v err=%v", q, st, err)
			}
		}
	})
}

// QueryAll answers the newest records and says when more exist: never the
// newest N presented as all of them.
func TestFormat4QueryAllReportsTruncation(t *testing.T) {
	onFormat4Engine(t, func(t *testing.T) {
		s := openFormat4ForTest(t, t.TempDir())
		defer s.Close()
		base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		var recs [][]byte
		for i := 0; i < 30; i++ {
			recs = append(recs, f2TestOMM(uint32(41000+i), base.Add(time.Duration(i)*time.Minute), "R651-"+string(rune('A'+i%26))))
		}
		if n, err := s.StoreBatch("OMM.fbs", recs, "peer-review", nil); err != nil || n != len(recs) {
			t.Fatalf("store: %d %v", n, err)
		}
		for _, tc := range []struct {
			limit, want, wantLimit int
			truncated              bool
		}{
			{30, 30, 30, false},
			{31, 30, 31, false},
			{29, 29, 29, true},
			{1, 1, 1, true},
			{0, 30, 1000, false},
			{20000, 30, QueryAllMaxRecords, false},
		} {
			page, err := s.QueryAll("OMM.fbs", tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Records) != tc.want || page.Truncated != tc.truncated || page.Limit != tc.wantLimit {
				t.Fatalf("QueryAll(OMM, %d): %d records, truncated=%v, limit=%d; want %d, %v, %d",
					tc.limit, len(page.Records), page.Truncated, page.Limit, tc.want, tc.truncated, tc.wantLimit)
			}
		}
		// Newest first: a truncated page drops the oldest record.
		page, err := s.QueryAll("OMM.fbs", 29)
		if err != nil {
			t.Fatal(err)
		}
		oldest := ComputeCID(recs[0])
		for _, r := range page.Records {
			if ComputeCID(r) == oldest {
				t.Fatal("the truncated page holds the oldest record, not the newest 29")
			}
		}
		if page, err := s.QueryAll("XYZ.fbs", 10); err == nil && (len(page.Records) != 0 || page.Truncated) {
			t.Fatalf("unknown type: %+v", page)
		}
	})
}
