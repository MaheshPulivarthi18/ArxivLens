package dlq

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"arxivlens/shared/events"
	"github.com/twmb/franz-go/pkg/kerr"
)

// fakeReader is an in-memory topic. Read delivers records in chunks of 3 (one chunk = one poll), honours [from, until)
// and fn's stop, and can fail after a scripted number of records. late records are appended once Watermarks has been taken.
type fakeReader struct {
	low     map[int32]int64
	log     map[int32][]Record
	late    map[int32]int // records appended to the partition right after the first Watermarks
	wmErr   error
	readErr error // returned by Read once failAt records have been delivered (-1: never)
	failAt  int
	polls   int
	wmCalls int
	reads   []string // "p:from-until"
}

func newFakeReader(parts map[int32][2]int64) *fakeReader { // partition -> {low, count}
	f := &fakeReader{low: map[int32]int64{}, log: map[int32][]Record{}, late: map[int32]int{}, failAt: -1}
	for p, lc := range parts {
		f.low[p], f.log[p] = lc[0], []Record{}
		f.add(p, int(lc[1]))
	}
	return f
}

func (f *fakeReader) add(p int32, n int) {
	for i := 0; i < n; i++ {
		o := f.low[p] + int64(len(f.log[p]))
		f.log[p] = append(f.log[p], Record{Partition: p, Offset: o, Value: []byte("{}"),
			Payload: &events.DLQPayload{OriginalKey: fmt.Sprintf("k%d-%d", p, o), ErrorType: "E"}})
	}
}

func (f *fakeReader) Watermarks(_ context.Context, _ string) (map[int32]Watermark, error) {
	f.wmCalls++
	if f.wmErr != nil {
		return nil, f.wmErr
	}
	wm := map[int32]Watermark{}
	for p, recs := range f.log {
		wm[p] = Watermark{Low: f.low[p], High: f.low[p] + int64(len(recs))}
	}
	for p, n := range f.late {
		f.add(p, n)
	}
	f.late = nil
	return wm, nil
}

func (f *fakeReader) Read(_ context.Context, _ string, p int32, from, until int64, fn func(Record) bool) error {
	f.reads = append(f.reads, fmt.Sprintf("%d:%d-%d", p, from, until))
	var in []Record
	for _, r := range f.log[p] {
		if r.Offset >= from && r.Offset < until {
			in = append(in, r)
		}
	}
	for len(in) > 0 {
		chunk := in[:min(3, len(in))]
		in = in[len(chunk):]
		f.polls++
		for _, r := range chunk {
			if f.failAt == 0 {
				return f.readErr
			}
			f.failAt--
			if !fn(r) {
				return nil
			}
		}
	}
	return nil
}

func po(recs []Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = fmt.Sprintf("%d/%d", r.Partition, r.Offset)
	}
	return out
}

func span(p int32, from, to int64) []string { // "p/from" .. "p/to-1"
	var out []string
	for o := from; o < to; o++ {
		out = append(out, fmt.Sprintf("%d/%d", p, o))
	}
	return out
}

func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func i32(v int32) *int32 { return &v }

func TestListPagesToHighWatermark(t *testing.T) {
	cases := []struct {
		name      string
		parts     map[int32][2]int64
		late      map[int32]int
		opt       ListOptions
		wantPages [][]string
		wantWarn  []string
	}{
		{name: "1 partition, 25 records, page 10: 3 pages", parts: map[int32][2]int64{0: {0, 25}}, opt: ListOptions{PageSize: 10},
			wantPages: [][]string{span(0, 0, 10), span(0, 10, 20), span(0, 20, 25)}},
		{name: "3 partitions, one empty: union is every record; a full last page is end", parts: map[int32][2]int64{0: {0, 4}, 1: {7, 0}, 2: {2, 5}},
			opt: ListOptions{PageSize: 3}, wantPages: [][]string{span(0, 0, 3), cat(span(0, 3, 4), span(2, 2, 4)), span(2, 4, 7)}},
		{name: "a page that fills at a partition's end before empty partitions is end", parts: map[int32][2]int64{0: {0, 3}, 1: {5, 0}, 2: {0, 0}},
			opt: ListOptions{PageSize: 3}, wantPages: [][]string{span(0, 0, 3)}},
		{name: "a page that fills at a partition's end: Next is the next partition's Low (0)", parts: map[int32][2]int64{0: {0, 3}, 1: {0, 3}},
			opt: ListOptions{PageSize: 3}, wantPages: [][]string{span(0, 0, 3), span(1, 0, 3)}},
		{name: "a page that fills at a partition's end: Next is the next partition's Low (5), no warning", parts: map[int32][2]int64{0: {0, 3}, 1: {5, 2}},
			opt: ListOptions{PageSize: 3}, wantPages: [][]string{span(0, 0, 3), span(1, 5, 7)}},
		{name: "a page that fills at a partition's end: Next skips an empty partition", parts: map[int32][2]int64{0: {0, 2}, 1: {9, 0}, 2: {4, 3}},
			opt: ListOptions{PageSize: 2}, wantPages: [][]string{span(0, 0, 2), span(2, 4, 6), span(2, 6, 7)}},
		{name: "From at Low (Low > 0) is not an expiry", parts: map[int32][2]int64{0: {4, 3}},
			opt: ListOptions{From: Cursor{Partition: 0, Offset: 4, set: true}}, wantPages: [][]string{span(0, 4, 7)}},
		{name: "From at a partition's High goes on to later partitions", parts: map[int32][2]int64{0: {0, 3}, 1: {0, 2}},
			opt: ListOptions{From: Cursor{Partition: 0, Offset: 3, set: true}}, wantPages: [][]string{span(1, 0, 2)}},
		{name: "Partition on an empty partition is one empty page and end", parts: map[int32][2]int64{0: {0, 3}, 1: {6, 0}},
			opt: ListOptions{Partition: i32(1)}, wantPages: [][]string{{}}},
		{name: "records appended after the snapshot are not returned", parts: map[int32][2]int64{0: {0, 5}, 1: {0, 2}}, late: map[int32]int{0: 3, 1: 4},
			opt: ListOptions{PageSize: 4}, wantPages: [][]string{span(0, 0, 4), cat(span(0, 4, 5), span(1, 0, 2))}},
		{name: "Partition restricts the listing", parts: map[int32][2]int64{0: {0, 5}, 1: {0, 5}, 2: {3, 4}}, opt: ListOptions{Partition: i32(2), PageSize: 3},
			wantPages: [][]string{span(2, 3, 6), span(2, 6, 7)}},
		{name: "From below Low warns and starts at Low", parts: map[int32][2]int64{0: {0, 2}, 1: {10, 5}, 2: {0, 2}},
			opt: ListOptions{From: Cursor{Partition: 1, Offset: 3, set: true}}, wantPages: [][]string{cat(span(1, 10, 15), span(2, 0, 2))},
			wantWarn: []string{"WARNING partition 1: offsets 3..9 expired"}},
		{name: "From mid-partition skips earlier partitions and offsets", parts: map[int32][2]int64{0: {0, 9}, 1: {0, 9}},
			opt: ListOptions{From: Cursor{Partition: 0, Offset: 7, set: true}, PageSize: 5}, wantPages: [][]string{cat(span(0, 7, 9), span(1, 0, 3)), span(1, 3, 8), span(1, 8, 9)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeReader(tc.parts)
			f.late = tc.late
			m := NewManager(f, nil, nil)
			opt := tc.opt
			var pages [][]string
			var warns []string
			for i := 0; i < 10; i++ { // a bug that never reaches the end fails the page count instead of hanging
				page, err := m.List(context.Background(), "t.dlq", opt)
				if err != nil {
					t.Fatalf("page %d: %v", i, err)
				}
				pages, warns = append(pages, po(page.Records)), append(warns, page.Warnings...)
				if !page.Next.IsSet() {
					break
				}
				if i < len(tc.wantPages)-1 && len(tc.wantPages[i+1]) > 0 && page.Next.String() != tc.wantPages[i+1][0] {
					t.Errorf("page %d: Next = %s, want %s", i, page.Next, tc.wantPages[i+1][0])
				}
				opt.From, opt.Snapshot = page.Next, page.Watermarks // as dlq list --all: stay on the start-time snapshot
			}
			if !reflect.DeepEqual(pages, tc.wantPages) {
				t.Errorf("pages = %v\nwant    %v", pages, tc.wantPages)
			}
			if !reflect.DeepEqual(warns, tc.wantWarn) {
				t.Errorf("warnings = %q, want %q", warns, tc.wantWarn)
			}
			if tc.wantPages[0] != nil && len(tc.wantPages[0]) > 3 && f.polls <= len(pages) {
				t.Errorf("%d polls for %d pages: the fake should need several reads per page", f.polls, len(pages))
			}
		})
	}
}

func TestListPassesSnapshotHighAsUntil(t *testing.T) {
	f := newFakeReader(map[int32][2]int64{0: {2, 3}, 1: {0, 0}})
	f.late = map[int32]int{0: 5}
	if _, err := NewManager(f, nil, nil).List(context.Background(), "t.dlq", ListOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"0:2-5", "1:0-0"}; !reflect.DeepEqual(f.reads, want) {
		t.Errorf("Read calls = %v, want %v (until = start-time High)", f.reads, want)
	}
}

func TestListErrorsAreNotEnd(t *testing.T) {
	stall := fmt.Errorf("%w: t.dlq/0 at offset 4", ErrPartitionStalled)
	poll := errors.New("poll: broker gone")
	cases := []struct {
		name     string
		mutate   func(*fakeReader)
		opt      ListOptions
		wantIs   error
		wantText string
		wantRecs int
	}{
		{name: "stall", mutate: func(f *fakeReader) { f.readErr, f.failAt = fmt.Errorf("dlq: read: %w", stall), 4 }, wantIs: ErrPartitionStalled, wantRecs: 4},
		{name: "poll error", mutate: func(f *fakeReader) { f.readErr, f.failAt = fmt.Errorf("dlq: poll t.dlq/1: %w", poll), 0 }, wantIs: poll},
		{name: "missing topic (AC6)", mutate: func(f *fakeReader) {
			f.wmErr = fmt.Errorf("dlq: metadata for no.such.dlq: %w", kerr.UnknownTopicOrPartition)
		}, wantIs: kerr.UnknownTopicOrPartition, wantText: "dlq: topic t.dlq does not exist (check --topic; compose's kafka-init creates the three DLQs)"},
		{name: "other watermark error", mutate: func(f *fakeReader) { f.wmErr = poll }, wantIs: poll},
		{name: "no such --partition", opt: ListOptions{Partition: i32(7)}, wantText: "dlq: partition 7 does not exist (the topic has 2 partitions)"},
		{name: "no such --from partition", opt: ListOptions{From: Cursor{Partition: 9, set: true}}, wantText: "dlq: partition 9 does not exist (the topic has 2 partitions)"},
		{name: "--from outside --partition", opt: ListOptions{Partition: i32(0), From: Cursor{Partition: 1, set: true}}, wantText: "dlq: --from 1/0 is not in --partition 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeReader(map[int32][2]int64{0: {0, 10}, 1: {0, 10}})
			if tc.mutate != nil {
				tc.mutate(f)
			}
			page, err := NewManager(f, nil, nil).List(context.Background(), "t.dlq", tc.opt)
			if err == nil {
				t.Fatalf("err = nil, want an error (records %v, next %v)", po(page.Records), page.Next)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("errors.Is(%v, %v) = false", err, tc.wantIs)
			}
			if tc.wantText != "" && err.Error() != tc.wantText {
				t.Errorf("err = %q, want %q", err, tc.wantText)
			}
			if len(page.Records) != tc.wantRecs || page.Next.IsSet() {
				t.Errorf("page = %v next %v, want %d records read before the error and no next cursor", po(page.Records), page.Next, tc.wantRecs)
			}
		})
	}
}

func TestParseCursor(t *testing.T) {
	for _, s := range []string{"0/0", "3/17", "11/9000000000"} {
		c, err := ParseCursor(s)
		if err != nil || !c.IsSet() || c.String() != s {
			t.Errorf("ParseCursor(%q) = %v (set %v), %v; want it back unchanged", s, c, c.IsSet(), err)
		}
	}
	for _, s := range []string{"", "3", "3/", "/5", "a/b", "-1/0", "0/-1", "3/5/7", "3 /5", "2147483648/0"} {
		if c, err := ParseCursor(s); err == nil || c.IsSet() || !strings.Contains(err.Error(), "want P/O") {
			t.Errorf("ParseCursor(%q) = %v, %v; want a P/O error", s, c, err)
		}
	}
}

// fakePublisher records every publish; failOn (1-based call number, 0 = never) returns an error instead.
type fakePublisher struct {
	calls  int
	failOn int
	sent   []string // "P/O=event_id" of each acked publish, from the envelope's payload marker
	ids    map[string]string
	acked  func() // called after each successful publish (the broker ack)
}

func (f *fakePublisher) Publish(_ context.Context, topic string, e events.EventEnvelope) error {
	f.calls++
	if f.acked != nil {
		defer f.acked()
	}
	if f.calls == f.failOn {
		return errors.New("broker down")
	}
	po, _ := e.Payload["po"].(string)
	if po == "" { // a re-enveloped raw payload carries the marker as its value
		po, _ = e.Payload["raw_po"].(string)
	}
	f.sent = append(f.sent, po)
	if f.ids == nil {
		f.ids = map[string]string{}
	}
	f.ids[po+"#"+fmt.Sprint(len(f.sent))] = e.EventID
	if topic != "papers.downloaded" || e.EventID == "" || e.Attempt != 0 {
		return fmt.Errorf("bad publish to %s: %+v", topic, e)
	}
	return nil
}

// fakeStore is an in-memory Store: per-partition checkpoints, a log of resolved offsets, parked rows, an optional held
// lock. seq orders writes (Postgres now()): ReplayCount counts replayed rows with seq >= the event's last unpark.
type fakeStore struct {
	cps         map[int32]int64
	log         map[string]Resolution // "P/O"
	parked      map[string]Resolution // "P/O"
	out         map[string]bool       // "P/O" parked rows that were unparked
	seq         int
	at          map[string]int // "P/O" of log and parked rows -> write seq
	unparkedAt  map[string]int // event_id -> seq of its last unpark
	calls       []Resolution   // every MarkResolved
	countErr    error
	held        bool
	lockCalls   int
	unlocks     int
	marks       int
	failMarkAt  string // "P/O": MarkResolved for that record fails (once)
	cpErr       error
	resolvedErr error
	lockErr     error
}

func newFakeStore() *fakeStore {
	return &fakeStore{cps: map[int32]int64{}, log: map[string]Resolution{}, parked: map[string]Resolution{}, out: map[string]bool{},
		at: map[string]int{}, unparkedAt: map[string]int{}}
}

// prior writes n replayed log rows for ev on partition 9 (not in any test topic), as earlier replay runs would have.
func (s *fakeStore) prior(ev string, n int) {
	for i := 0; i < n; i++ {
		s.seq++
		k := fmt.Sprintf("9/%d", s.seq)
		s.log[k], s.at[k] = Resolution{Partition: 9, Offset: int64(s.seq), Outcome: OutcomeReplayed, EventID: ev}, s.seq
	}
}

func (s *fakeStore) ReplayCount(_ context.Context, _ string, ev string) (int, error) {
	n := 0
	for k, r := range s.log {
		if r.Outcome == OutcomeReplayed && r.EventID == ev && s.at[k] >= s.unparkedAt[ev] {
			n++
		}
	}
	return n, s.countErr
}

func (s *fakeStore) Parked(_ context.Context, _ string, ev string) ([]ParkedRecord, error) {
	var keys []string
	for k, r := range s.parked {
		if !s.out[k] && (ev == "" || r.EventID == ev) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return s.at[keys[i]] > s.at[keys[j]] }) // newest first
	var rows []ParkedRecord
	for _, k := range keys {
		r := s.parked[k]
		rows = append(rows, ParkedRecord{Partition: r.Partition, Offset: r.Offset, EventID: r.EventID, TargetTopic: r.TargetTopic, Replays: r.Replays})
	}
	return rows, nil
}

func (s *fakeStore) MarkUnparked(ctx context.Context, r Resolution) error {
	if err := ctx.Err(); err != nil { // like pgx: a cancelled ctx fails the tx
		return err
	}
	n := 0
	s.seq++
	for k, p := range s.parked {
		if p.EventID == r.EventID && !s.out[k] {
			s.out[k], n = true, n+1
		}
	}
	if n == 0 {
		return errors.New("no parked row left")
	}
	k := fmt.Sprintf("%d/%d", r.Partition, r.Offset)
	s.log[k], s.at[k], s.unparkedAt[r.EventID] = r, s.seq, s.seq
	return nil
}

func (s *fakeStore) TryLock(context.Context, string) (func(), bool, string, error) {
	s.lockCalls++
	if s.lockErr != nil {
		return nil, false, "", s.lockErr
	}
	if s.held {
		return nil, false, "pid 42 on 10.0.0.9, since 2026-11-28T00:00:00Z", nil
	}
	s.held = true
	return func() { s.held = false; s.unlocks++ }, true, "", nil
}

func (s *fakeStore) Checkpoints(context.Context, string) (map[int32]int64, error) {
	out := map[int32]int64{}
	for p, o := range s.cps {
		out[p] = o
	}
	return out, s.cpErr
}

func (s *fakeStore) Resolved(_ context.Context, _ string, p int32, from int64) (map[int64]bool, error) {
	if s.resolvedErr != nil {
		return nil, s.resolvedErr
	}
	out := map[int64]bool{}
	for _, m := range []map[string]Resolution{s.log, s.parked} {
		for _, r := range m {
			if r.Partition == p && r.Offset >= from {
				out[r.Offset] = true
			}
		}
	}
	return out, nil
}

func (s *fakeStore) MarkResolved(ctx context.Context, r Resolution) error {
	s.marks++
	s.calls = append(s.calls, r)
	if err := ctx.Err(); err != nil { // like pgx: a cancelled ctx fails the tx
		return err
	}
	if k := fmt.Sprintf("%d/%d", r.Partition, r.Offset); r.Outcome != "" && k == s.failMarkAt {
		s.failMarkAt = ""
		return errors.New("connection reset")
	}
	if k := fmt.Sprintf("%d/%d", r.Partition, r.Offset); r.Outcome == OutcomeParked {
		s.seq++
		s.parked[k], s.at[k] = r, s.seq
	} else if r.Outcome != "" {
		s.seq++
		s.log[k], s.at[k] = r, s.seq
	}
	if r.Next > s.cps[r.Partition] {
		s.cps[r.Partition] = r.Next
	}
	return nil
}

// dlqTopic builds a fake DLQ: spec per partition, one letter per record. A/B: full envelopes with that error_type;
// R: raw payload (re-enveloped, deterministic ID); U: nil original_value (unreplayable); X: undecodable bytes.
func dlqTopic(spec map[int32]string) *fakeReader {
	f := &fakeReader{low: map[int32]int64{}, log: map[int32][]Record{}, failAt: -1}
	for p, kinds := range spec {
		f.log[p] = []Record{}
		for o, k := range kinds {
			po := fmt.Sprintf("%d/%d", p, o)
			r := Record{Partition: p, Offset: int64(o), Timestamp: time.UnixMilli(1764000000000 + int64(o)), Value: []byte("{}")}
			pl := &events.DLQPayload{OriginalTopic: "papers.downloaded", OriginalKey: "2401.0000" + fmt.Sprint(o), ErrorType: string(k)}
			switch k {
			case 'A', 'B':
				pl.OriginalValue = map[string]interface{}{"event_id": "ev-" + po, "event_type": "papers.downloaded",
					"paper_id": pl.OriginalKey, "attempt": float64(3), "payload": map[string]interface{}{"po": po}}
			case 'R':
				pl.OriginalValue = map[string]interface{}{"raw_po": po}
			case 'X':
				pl = nil
			}
			r.Payload = pl
			f.log[p] = append(f.log[p], r)
		}
	}
	return f
}

func runReplay(t *testing.T, r *fakeReader, pub *fakePublisher, st *fakeStore, opt ReplayOptions) (ReplayResult, error) {
	t.Helper()
	res, err := NewManager(r, pub, st).Replay(context.Background(), "papers.downloaded.dlq", opt)
	if st.held && !opt.DryRun {
		t.Errorf("lock still held after Replay returned (err %v)", err)
	}
	return res, err
}

// AC3: two runs of --limit N over 2N records publish 1..N then N+1..2N in (partition, offset) order; a third publishes 0.
func TestReplayResumes(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AAAA", 1: "AA"}), &fakePublisher{}, newFakeStore()
	want := [][]string{{"0/0", "0/1", "0/2"}, {"0/3", "1/0", "1/1"}, nil}
	for run, w := range want {
		before := len(pub.sent)
		res, err := runReplay(t, r, pub, st, ReplayOptions{Limit: 3})
		if got := pub.sent[before:]; err != nil || !reflect.DeepEqual(got, w) && !(len(got) == 0 && len(w) == 0) || res.Published != len(w) {
			t.Fatalf("run %d: err %v, published %v (count %d), want %v", run+1, err, got, res.Published, w)
		}
	}
	if !reflect.DeepEqual(st.cps, map[int32]int64{0: 4, 1: 2}) || len(st.log) != 6 || st.lockCalls != 3 || st.unlocks != 3 {
		t.Errorf("checkpoints %v, %d log rows, %d locks / %d unlocks; want {0:4 1:2} = High, 6, 3/3", st.cps, len(st.log), st.lockCalls, st.unlocks)
	}
}

// AC4 + AC9: MarkResolved fails right after record k was acked. The checkpoint stays at k, and the next run publishes k
// again with the identical event_id (original for an envelope, deterministic ULID for a raw payload), then carries on.
func TestReplayCrashAfterPublish(t *testing.T) {
	for _, kind := range []string{"AAAAA", "AARAA"} {
		t.Run(kind, func(t *testing.T) {
			r, pub, st := dlqTopic(map[int32]string{0: kind}), &fakePublisher{}, newFakeStore()
			st.failMarkAt = "0/2"
			if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err == nil || !strings.Contains(err.Error(), "mark 0/2 resolved") {
				t.Fatalf("run 1 err = %v, want the MarkResolved error for 0/2", err)
			}
			if st.cps[0] != 2 || st.log["0/2"].Outcome != "" || !reflect.DeepEqual(pub.sent, []string{"0/0", "0/1", "0/2"}) {
				t.Fatalf("after run 1: checkpoint %d (want 2), 0/2 logged %v, sent %v", st.cps[0], st.log["0/2"].Outcome != "", pub.sent)
			}
			first := pub.ids["0/2#3"]
			if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(pub.sent, []string{"0/0", "0/1", "0/2", "0/2", "0/3", "0/4"}) || pub.ids["0/2#4"] != first || first == "" {
				t.Errorf("run 2 sent %v, 0/2 ids %q then %q; want 0/2 again with the same id, then 0/3, 0/4", pub.sent, first, pub.ids["0/2#4"])
			}
			if st.cps[0] != 5 || st.log["0/2"].EventID != first {
				t.Errorf("checkpoint %d, logged id %q; want 5 and %q", st.cps[0], st.log["0/2"].EventID, first)
			}
		})
	}
	// A Publish error stops the run before any row: the checkpoint never passes an un-acked publish.
	r, pub, st := dlqTopic(map[int32]string{0: "AAA"}), &fakePublisher{failOn: 2}, newFakeStore()
	if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err == nil || !strings.Contains(err.Error(), "nothing marked resolved") {
		t.Fatalf("err = %v, want the publish error", err)
	}
	if _, ok := st.log["0/1"]; ok || st.cps[0] != 1 || st.marks != 1 {
		t.Fatalf("after a failed publish of 0/1: log %v, checkpoint %d, %d marks; want no 0/1 row, checkpoint 1, 1 mark", st.log, st.cps[0], st.marks)
	}
}

// AC5: --error-type A publishes only As and pins each checkpoint at its first B; a run without the filter publishes
// only the Bs. Unreplayable records are resolved under any filter. Every record is published exactly once overall.
func TestReplayFilterKeepsSkippedEligible(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "ABAUBAX", 1: "BA"}), &fakePublisher{}, newFakeStore()
	if _, err := runReplay(t, r, pub, st, ReplayOptions{ErrorType: "a"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pub.sent, []string{"0/0", "0/2", "0/5", "1/1"}) || !reflect.DeepEqual(st.cps, map[int32]int64{0: 1}) {
		t.Fatalf("filtered run: sent %v, checkpoints %v; want the As, checkpoint 0=1 (first B) and none for 1", pub.sent, st.cps)
	}
	if st.log["0/3"].Outcome != OutcomeUnreplayable || st.log["0/6"].Outcome != OutcomeUnreplayable {
		t.Fatalf("unreplayable 0/3 (nil value) and 0/6 (undecodable) not resolved under the filter: %v", st.log)
	}
	if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pub.sent[4:], []string{"0/1", "0/4", "1/0"}) || !reflect.DeepEqual(st.cps, map[int32]int64{0: 7, 1: 2}) {
		t.Errorf("unfiltered run: sent %v, checkpoints %v; want only the Bs, then checkpoints at High {0:7 1:2}", pub.sent[4:], st.cps)
	}
	seen := map[string]int{}
	for _, po := range pub.sent {
		if seen[po]++; seen[po] > 1 {
			t.Errorf("%s published twice", po)
		}
	}
	if len(seen) != 7 {
		t.Errorf("%d records published, want 7 (every A and B)", len(seen))
	}
}

// AC6: a dry run takes no lock, publishes and writes nothing, and lists what a real run then publishes, same IDs.
func TestReplayDryRun(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AUARX", 1: "BX"}), &fakePublisher{}, newFakeStore()
	st.cps[0] = 1
	dry, err := runReplay(t, r, nil, st, ReplayOptions{DryRun: true})
	if err != nil || pub.calls != 0 || st.marks != 0 || st.lockCalls != 0 || !reflect.DeepEqual(st.cps, map[int32]int64{0: 1}) {
		t.Fatalf("dry run: err %v, %d publishes, %d marks, %d locks, checkpoints %v; want 0, 0, 0, unchanged", err, pub.calls, st.marks, st.lockCalls, st.cps)
	}
	real, err := runReplay(t, r, pub, st, ReplayOptions{})
	if err != nil || dry.Published != pub.calls || dry.Published != 3 || !reflect.DeepEqual(dry.Items, real.Items) {
		t.Errorf("dry %d items %+v\nreal %d publishes, items %+v", dry.Published, dry.Items, pub.calls, real.Items)
	}
	if it := dry.Items[0]; it.Partition != 0 || it.Offset != 1 || it.Outcome != OutcomeUnreplayable {
		t.Errorf("first dry-run item %+v, want 0/1 unreplayable (0/0 is below the checkpoint)", it)
	}
	if it := dry.Items[1]; it.Offset != 2 || it.EventID != "ev-0/2" {
		t.Errorf("dry-run item %+v, want 0/2 with event_id ev-0/2", it)
	}
}

// AC8: while another session holds the lock, Replay returns ErrLocked before any Kafka read or publish.
func TestReplayRefusedWhileLocked(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AA"}), &fakePublisher{}, newFakeStore()
	st.held = true
	_, err := NewManager(r, pub, st).Replay(context.Background(), "papers.downloaded.dlq", ReplayOptions{})
	if !errors.Is(err, ErrLocked) || !strings.HasPrefix(err.Error(), "another 'dlq replay' holds the lock for papers.downloaded.dlq (pid 42 on 10.0.0.9") {
		t.Fatalf("err = %v, want ErrLocked naming the topic and holder", err)
	}
	if len(r.reads) != 0 || r.wmCalls != 0 || pub.calls != 0 || st.marks != 0 {
		t.Errorf("%d reads, %d Watermarks, %d publishes, %d marks; want all 0", len(r.reads), r.wmCalls, pub.calls, st.marks)
	}
}

// AC7: Postgres down or not migrated stops Replay, real or dry, before any Kafka read or publish.
func TestReplayNeedsMigratedStore(t *testing.T) {
	pub := &fakePublisher{}
	for _, dry := range []bool{false, true} {
		r, st := dlqTopic(map[int32]string{0: "AA"}), newFakeStore()
		st.cpErr = errors.New(`relation "dlq_replay_checkpoints" does not exist`)
		_, err := NewManager(r, pub, st).Replay(context.Background(), "t.dlq", ReplayOptions{DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "run 'arxivlens migrate'") || r.wmCalls != 0 || len(r.reads) != 0 || pub.calls != 0 {
			t.Errorf("dry=%v not migrated: err %v, %d Watermarks, %d reads, %d publishes; want a migrate hint before any Kafka read", dry, err, r.wmCalls, len(r.reads), pub.calls)
		}
	}
}

// Expired offsets warn and move the checkpoint to Low; a stall keeps every checkpoint already written and is an error.
func TestReplayExpiredAndStall(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AAAAA"}), &fakePublisher{}, newFakeStore()
	r.low[0], r.log[0] = 3, r.log[0][3:]
	st.cps[0] = 1
	res, err := runReplay(t, r, pub, st, ReplayOptions{})
	if err != nil || !reflect.DeepEqual(res.Warnings, []string{"WARNING partition 0: offsets 1..2 expired before replay"}) ||
		!reflect.DeepEqual(pub.sent, []string{"0/3", "0/4"}) || st.cps[0] != 5 || !reflect.DeepEqual(r.reads, []string{"0:3-5"}) {
		t.Fatalf("err %v, warnings %v, sent %v, checkpoint %d, reads %v; want the reader to start at Low (0:3-5)", err, res.Warnings, pub.sent, st.cps[0], r.reads)
	}
	// Every record expired (checkpoint 1 < Low = High = 3): a real run moves the checkpoint to Low, a dry run writes nothing.
	for _, dry := range []bool{false, true} {
		r, st := dlqTopic(map[int32]string{0: ""}), newFakeStore()
		r.low[0], st.cps[0] = 3, 1
		res, err := runReplay(t, r, &fakePublisher{}, st, ReplayOptions{DryRun: dry})
		want, wantMarks := int64(3), 1
		if dry {
			want, wantMarks = 1, 0
		}
		if err != nil || st.cps[0] != want || st.marks != wantMarks || len(res.Warnings) != 1 || len(r.reads) != 0 {
			t.Errorf("all expired, dry=%v: err %v, checkpoint %d, %d marks, warnings %v, reads %v; want checkpoint %d, %d marks, 1 warning, no read",
				dry, err, st.cps[0], st.marks, res.Warnings, r.reads, want, wantMarks)
		}
	}
	r, pub, st = dlqTopic(map[int32]string{0: "AAAA"}), &fakePublisher{}, newFakeStore()
	r.readErr, r.failAt = fmt.Errorf("read: %w", ErrPartitionStalled), 2
	if _, err := runReplay(t, r, pub, st, ReplayOptions{}); !errors.Is(err, ErrPartitionStalled) || st.cps[0] != 2 {
		t.Errorf("stall: err %v, checkpoint %d; want ErrPartitionStalled and checkpoint 2 kept", err, st.cps[0])
	}
}

// A Resolved error stops the run before anything is published (otherwise resolved records would be re-published).
func TestReplayResolvedErrorStops(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AAA"}), &fakePublisher{}, newFakeStore()
	st.log["0/1"] = Resolution{Partition: 0, Offset: 1, Outcome: OutcomeReplayed}
	st.resolvedErr = errors.New("connection reset")
	if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err == nil || !strings.Contains(err.Error(), "connection reset") || pub.calls != 0 || st.marks != 0 {
		t.Errorf("err %v, %d publishes, %d marks; want the Resolved error, 0 publishes, 0 marks", err, pub.calls, st.marks)
	}
}

// AC6: a dry run whose partition ends on already-logged records moves no checkpoint (a real run does).
func TestReplayDryRunTailNoWrite(t *testing.T) {
	for _, dry := range []bool{true, false} {
		r, st := dlqTopic(map[int32]string{0: "AAA"}), newFakeStore()
		st.log["0/1"] = Resolution{Partition: 0, Offset: 1, Outcome: OutcomeReplayed}
		st.log["0/2"] = Resolution{Partition: 0, Offset: 2, Outcome: OutcomeReplayed}
		st.cps[0] = 1
		_, err := runReplay(t, r, &fakePublisher{}, st, ReplayOptions{DryRun: dry})
		if want := map[bool]int64{true: 1, false: 3}[dry]; err != nil || st.cps[0] != want || dry && st.marks != 0 {
			t.Errorf("dry=%v: err %v, checkpoint %d, %d marks; want checkpoint %d (0 marks in a dry run)", dry, err, st.cps[0], st.marks, want)
		}
	}
}

// --limit counts published records only: unreplayable ones before them don't use it up.
func TestReplayLimitCountsPublishedOnly(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "UXAA"}), &fakePublisher{}, newFakeStore()
	res, err := runReplay(t, r, pub, st, ReplayOptions{Limit: 1})
	if err != nil || res.Published != 1 || !reflect.DeepEqual(pub.sent, []string{"0/2"}) || len(res.Items) != 3 {
		t.Errorf("err %v, published %d, sent %v, %d items; want 0/2 published after 2 unreplayables", err, res.Published, pub.sent, len(res.Items))
	}
}

// A payload without original_topic is replayed to the DLQ name minus ".dlq", never back into the DLQ.
func TestReplayTargetFallback(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "A"}), &fakePublisher{}, newFakeStore()
	r.log[0][0].Payload.OriginalTopic = ""
	res, err := runReplay(t, r, pub, st, ReplayOptions{})
	if err != nil || len(res.Items) != 1 || res.Items[0].Target != "papers.downloaded" || pub.calls != 1 {
		t.Errorf("err %v, items %+v; want one publish to papers.downloaded", err, res.Items)
	}
}

// AC9 at the Manager level: each raw-payload record is published with replayID of its own (topic, partition, offset,
// Kafka timestamp), so two raw records never share an event_id (which the processor's ledger would dedupe away).
func TestReplayRawIDsPerRecord(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "RR", 1: "R"}), &fakePublisher{}, newFakeStore()
	r.log[1][0].Timestamp = r.log[1][0].Timestamp.Add(time.Hour) // partitions differ in time as well as coordinates
	if _, err := runReplay(t, r, pub, st, ReplayOptions{}); err != nil || !reflect.DeepEqual(pub.sent, []string{"0/0", "0/1", "1/0"}) {
		t.Fatalf("err %v, sent %v; want 0/0 0/1 1/0", err, pub.sent)
	}
	seen := map[string]bool{}
	for i, po := range pub.sent {
		var p int32
		var o int64
		fmt.Sscanf(po, "%d/%d", &p, &o)
		got, want := pub.ids[fmt.Sprintf("%s#%d", po, i+1)], replayID(source{"papers.downloaded.dlq", p, o, r.log[p][o].Timestamp})
		if got != want || seen[got] {
			t.Errorf("%s published with %q (duplicate %v), want its own replayID %q", po, got, seen[got], want)
		}
		seen[got] = true
	}
}

// AC8: a TryLock error (Postgres gone) stops the run before any read or publish.
func TestReplayLockErrorStops(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AA"}), &fakePublisher{}, newFakeStore()
	st.lockErr = errors.New("conn reset")
	_, err := runReplay(t, r, pub, st, ReplayOptions{})
	if err == nil || !strings.Contains(err.Error(), "conn reset") || errors.Is(err, ErrLocked) || pub.calls != 0 || len(r.reads) != 0 || r.wmCalls != 0 {
		t.Errorf("err %v, %d publishes, %d reads, %d Watermarks; want the lock error and nothing read or published", err, pub.calls, len(r.reads), r.wmCalls)
	}
}

// A SIGINT (ctx cancelled) right after a publish ack still commits that record and the tail checkpoint, so the next
// run doesn't re-publish it: MarkResolved runs with context.WithoutCancel.
func TestReplayCommitSurvivesCancel(t *testing.T) {
	r, st := dlqTopic(map[int32]string{0: "AA"}), newFakeStore()
	st.log["0/1"] = Resolution{Partition: 0, Offset: 1, Outcome: OutcomeReplayed}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub := &fakePublisher{acked: cancel}
	_, err := NewManager(r, pub, st).Replay(ctx, "papers.downloaded.dlq", ReplayOptions{})
	if err != nil || st.log["0/0"].Outcome != OutcomeReplayed || st.cps[0] != 2 || st.held {
		t.Errorf("err %v, 0/0 logged %q, checkpoint %d, lock held %v; want 0/0 committed, checkpoint 2 (tail), lock released",
			err, st.log["0/0"].Outcome, st.cps[0], st.held)
	}
}

// withEvent gives the full-envelope records at offsets offs of partition 0 the event_id ev (copies of one failing event).
func withEvent(r *fakeReader, ev string, offs ...int) *fakeReader {
	for _, o := range offs {
		r.log[0][o].Payload.OriginalValue["event_id"] = ev
	}
	return r
}

// AC2 (B-DLQ2): the threshold. Prior replayed rows of event E decide whether its next copy is parked or published.
func TestReplayParking(t *testing.T) {
	cases := []struct {
		name          string
		kinds         string
		prior, max    int
		unpark        bool
		wantPark      bool
		wantErrorType string
	}{
		{name: "3 prior rows parks", kinds: "A", prior: 3, max: 3, wantPark: true, wantErrorType: "A"},
		{name: "2 prior rows publishes", kinds: "A", prior: 2, max: 3},
		{name: "3 rows before last unpark publishes", kinds: "A", prior: 3, max: 3, unpark: true},
		{name: "MaxReplays 0 never parks", kinds: "A", prior: 5, max: 0},
		{name: "latest error_type recorded", kinds: "B", prior: 4, max: 3, wantPark: true, wantErrorType: "B"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, pub, st := withEvent(dlqTopic(map[int32]string{0: tc.kinds}), "E", 0), &fakePublisher{}, newFakeStore()
			st.prior("E", tc.prior)
			if tc.unpark {
				st.seq++
				st.unparkedAt["E"] = st.seq
			}
			res, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: tc.max})
			if err != nil || st.cps[0] != 1 || len(res.Items) != 1 {
				t.Fatalf("err %v, checkpoint %d, items %+v; want no error, checkpoint 1 (past 0/0), one item", err, st.cps[0], res.Items)
			}
			if !tc.wantPark {
				if pub.calls != 1 || len(st.parked) != 0 || res.Published != 1 || res.Parked != 0 {
					t.Errorf("%d publishes, parked rows %v, published=%d parked=%d; want 1 publish, no parked row", pub.calls, st.parked, res.Published, res.Parked)
				}
				return
			}
			p := st.parked["0/0"]
			if pub.calls != 0 || len(st.parked) != 1 || res.Parked != 1 || res.Published != 0 || res.Items[0].Outcome != OutcomeParked {
				t.Fatalf("%d publishes, parked rows %v, published=%d parked=%d, item %+v; want 0 publishes, one parked row", pub.calls, st.parked, res.Published, res.Parked, res.Items[0])
			}
			if p.EventID != "E" || p.ErrorType != tc.wantErrorType || p.Replays != tc.prior || p.PaperID != "2401.00000" || p.TargetTopic != "papers.downloaded" {
				t.Errorf("parked row %+v, want event E, error_type %s, replays %d, paper 2401.00000, target papers.downloaded", p, tc.wantErrorType, tc.prior)
			}
		})
	}
}

// AC3: a parked offset is resolved like a replayed one; filters and --limit keep their OPS-H7 meaning.
func TestReplayParkCheckpoint(t *testing.T) {
	t.Run("parked mid-partition does not pin; next run publishes 0 for it", func(t *testing.T) {
		r, pub, st := withEvent(dlqTopic(map[int32]string{0: "AAAA"}), "E", 1), &fakePublisher{}, newFakeStore()
		st.prior("E", 3)
		if res, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3, Limit: 2}); err != nil || res.Parked != 1 || st.cps[0] != 3 {
			t.Fatalf("run 1: err %v, parked %d, checkpoint %d; want 1 parked and checkpoint 3 (past 0/0, parked 0/1, 0/2)", err, res.Parked, st.cps[0])
		}
		res, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3})
		if err != nil || !reflect.DeepEqual(pub.sent, []string{"0/0", "0/2", "0/3"}) || res.Parked != 0 || len(st.parked) != 1 || st.cps[0] != 4 {
			t.Errorf("run 2: err %v, sent %v, parked %d (rows %d), checkpoint %d; want only 0/3 added, no new park, checkpoint 4", err, pub.sent, res.Parked, len(st.parked), st.cps[0])
		}
	})
	t.Run("filter-skipped before parked still pins", func(t *testing.T) {
		r, pub, st := withEvent(dlqTopic(map[int32]string{0: "BAA"}), "E", 0, 1), &fakePublisher{}, newFakeStore()
		st.prior("E", 3)
		if _, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3, ErrorType: "A"}); err != nil {
			t.Fatal(err)
		}
		if _, ok := st.cps[0]; ok || len(st.parked) != 1 || st.parked["0/1"].EventID != "E" || !reflect.DeepEqual(pub.sent, []string{"0/2"}) {
			t.Fatalf("filtered run: checkpoints %v, parked %v, sent %v; want no checkpoint (0/0 B pins it), only 0/1 parked, 0/2 sent", st.cps, st.parked, pub.sent)
		}
		res, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3})
		if err != nil || res.Parked != 1 || st.parked["0/0"].EventID != "E" || len(pub.sent) != 1 || st.cps[0] != 3 {
			t.Errorf("unfiltered run: err %v, parked %d %v, sent %v, checkpoint %d; want 0/0 parked now, nothing re-sent, checkpoint 3", err, res.Parked, st.parked, pub.sent, st.cps[0])
		}
	})
	t.Run("limit 1 with parked first publishes 1", func(t *testing.T) {
		r, pub, st := withEvent(dlqTopic(map[int32]string{0: "AA"}), "E", 0), &fakePublisher{}, newFakeStore()
		st.prior("E", 3)
		res, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3, Limit: 1})
		if err != nil || res.Published != 1 || res.Parked != 1 || !reflect.DeepEqual(pub.sent, []string{"0/1"}) || st.cps[0] != 2 {
			t.Errorf("err %v, published %d, parked %d, sent %v, checkpoint %d; want 0/0 parked, 0/1 published, checkpoint 2", err, res.Published, res.Parked, pub.sent, st.cps[0])
		}
	})
}

// AC3 (M6): the parked row and the checkpoint move are one MarkResolved call (one transaction). When it fails, neither is written.
func TestReplayParkAtomic(t *testing.T) {
	r, pub, st := withEvent(dlqTopic(map[int32]string{0: "AA"}), "E", 0), &fakePublisher{}, newFakeStore()
	st.prior("E", 3)
	st.failMarkAt = "0/0"
	if _, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3}); err == nil || !strings.Contains(err.Error(), "mark 0/0 resolved") {
		t.Fatalf("err = %v, want the MarkResolved error for 0/0", err)
	}
	if len(st.parked) != 0 || len(st.cps) != 0 || pub.calls != 0 || st.marks != 1 {
		t.Fatalf("after a failed park: parked %v, checkpoints %v, %d publishes, %d marks; want nothing written, 1 mark", st.parked, st.cps, pub.calls, st.marks)
	}
	st.calls, st.marks = nil, 0
	if _, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3}); err != nil {
		t.Fatal(err)
	}
	if len(st.calls) != 2 || st.calls[0].Outcome != OutcomeParked || st.calls[0].Next != 1 || st.calls[1].Outcome != OutcomeReplayed {
		t.Errorf("MarkResolved calls %+v; want exactly one per record, the first carrying the parked row and Next 1", st.calls)
	}
}

// AC4: a dry run says "would park" and writes nothing. The tally (M12): with two unresolved copies of one event and
// N = 1, the first is a would-be publish and the second a would-be park, as the real run then does.
func TestReplayParkDryRun(t *testing.T) {
	r, st := withEvent(dlqTopic(map[int32]string{0: "AA"}), "E", 0), newFakeStore()
	st.prior("E", 3)
	res, err := runReplay(t, r, nil, st, ReplayOptions{MaxReplays: 3, DryRun: true})
	if err != nil || res.Parked != 1 || res.Published != 1 || len(res.Items) != 1+1 || res.Items[0].Outcome != OutcomeParked ||
		st.marks != 0 || len(st.parked) != 0 || len(st.cps) != 0 || st.lockCalls != 0 {
		t.Fatalf("dry run: err %v, parked %d, published %d, items %+v, %d marks, parked rows %d, checkpoints %v, %d locks; want 0/0 would park, no writes",
			err, res.Parked, res.Published, res.Items, st.marks, len(st.parked), st.cps, st.lockCalls)
	}
	t.Run("tally row", func(t *testing.T) {
		r, pub, st := withEvent(dlqTopic(map[int32]string{0: "AA"}), "E", 0, 1), &fakePublisher{}, newFakeStore()
		dry, err := runReplay(t, r, nil, st, ReplayOptions{MaxReplays: 1, DryRun: true})
		if err != nil || dry.Published != 1 || dry.Parked != 1 || len(dry.Items) != 2 || dry.Items[1].Outcome != OutcomeParked {
			t.Fatalf("dry run: err %v, published %d, parked %d, items %+v; want 0/0 would replay, 0/1 would park", err, dry.Published, dry.Parked, dry.Items)
		}
		real, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 1})
		if err != nil || !reflect.DeepEqual(dry.Items, real.Items) || pub.calls != 1 {
			t.Errorf("real run: err %v, %d publishes, items %+v; want the dry run's items %+v", err, pub.calls, real.Items, dry.Items)
		}
	})
}

// M13: a ReplayCount error stops the run before any publish (never read as 0); a negative MaxReplays is refused before the lock.
func TestReplayParkCountErrorStops(t *testing.T) {
	r, pub, st := dlqTopic(map[int32]string{0: "AA"}), &fakePublisher{}, newFakeStore()
	st.countErr = errors.New("conn reset")
	_, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: 3})
	if err == nil || !strings.Contains(err.Error(), "run 'arxivlens migrate'") || !strings.Contains(err.Error(), "conn reset") || pub.calls != 0 || st.marks != 0 {
		t.Errorf("err %v, %d publishes, %d marks; want the store error naming migrate, 0 publishes, 0 marks", err, pub.calls, st.marks)
	}
	st.countErr = nil
	if _, err := runReplay(t, r, pub, st, ReplayOptions{MaxReplays: -1}); err == nil || !strings.Contains(err.Error(), "--max-replays -1: must be >= 0") || st.lockCalls != 1 {
		t.Errorf("MaxReplays -1: err %v, %d lock calls; want refused before the lock (still 1 from the first run)", err, st.lockCalls)
	}
}

// Unpark failure paths (B-DLQ2 Q7): an expired copy, and a cancel right after the publish ack still commits the unpark.
func TestUnparkExpiredAndCancel(t *testing.T) {
	r, pub, st := withEvent(dlqTopic(map[int32]string{0: "AAA"}), "E", 1, 2), &fakePublisher{}, newFakeStore()
	st.parked["0/1"], st.parked["0/2"] = Resolution{Partition: 0, Offset: 1, EventID: "E"}, Resolution{Partition: 0, Offset: 2, EventID: "E"}
	st.at["0/1"], st.at["0/2"] = 1, 2
	r.low[0], r.log[0] = 3, nil
	if _, err := NewManager(r, pub, st).Unpark(context.Background(), "t.dlq", "E", false); err == nil ||
		err.Error() != "dlq: parked copy 0/2 of E expired from t.dlq (retention); re-ingest the paper instead" || pub.calls != 0 || st.held {
		t.Fatalf("expired: err %v, %d publishes, lock held %v; want the retention error, 0 publishes, lock released", err, pub.calls, st.held)
	}
	r = withEvent(dlqTopic(map[int32]string{0: "AAA"}), "E", 1, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub.acked = cancel
	res, err := NewManager(r, pub, st).Unpark(ctx, "t.dlq", "E", false)
	if n, _ := st.ReplayCount(ctx, "t.dlq", "E"); err != nil || res.Offset != 2 || !st.out["0/1"] || !st.out["0/2"] || st.log["0/2"].Outcome != OutcomeReplayed || n != 1 {
		t.Errorf("cancel after ack: err %v, res %+v, unparked %v, log 0/2 %+v, count %d; want 0/2 published and unparked, count 1 (try 1 of N)", err, res, st.out, st.log["0/2"], n)
	}
}
