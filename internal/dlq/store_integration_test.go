//go:build integration

// Replay state on real PostgreSQL (and Kafka for the end-to-end run), B-PIPE and B-DLQ2. Each test applies migrations
// 000004 and 000006 itself (IF NOT EXISTS) and uses its own DLQ topic name. Run by .github/workflows/db.yml:
//
//	DATABASE_URL=postgres://... KAFKA_BROKERS=localhost:9092 go test -tags integration -v ./internal/dlq/
package dlq

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"arxivlens/internal/kafka"
	"arxivlens/shared/events"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// pgIT returns a migrated pool (skips without DATABASE_URL) and deletes topic's replay rows at cleanup.
func pgIT(t *testing.T, topic string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"000004_dlq_replay.up.sql", "000006_dlq_replay_parked.up.sql"} {
		sql, rerr := os.ReadFile(filepath.Join("..", "..", "migrations", f))
		if err = rerr; err == nil {
			_, err = pool.Exec(ctx, string(sql))
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, tbl := range []string{"dlq_replay_log", "dlq_replay_checkpoints", "dlq_replay_parked"} {
			_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE dlq_topic = $1", topic)
		}
		pool.Close()
	})
	return pool
}

func TestPGStore_Integration(t *testing.T) {
	topic := fmt.Sprintf("it.dlq.store.%d", time.Now().UnixNano())
	other := topic + ".other" // another DLQ: its rows must never leak into topic's queries
	s, ctx := NewPGStore(pgIT(t, topic)), context.Background()
	pgIT(t, other) // cleanup of other's rows
	steps := []Resolution{
		{DLQTopic: topic, Partition: 0, Offset: 0, Outcome: OutcomeReplayed, TargetTopic: "papers.downloaded", EventID: "e0", Next: 1},
		{DLQTopic: topic, Partition: 0, Offset: 2, Outcome: OutcomeUnreplayable}, // after a filtered record: no checkpoint move
		{DLQTopic: topic, Partition: 0, Offset: 2, Outcome: OutcomeUnreplayable}, // the same record again: no error
		{DLQTopic: topic, Partition: 0, Next: 1},                                 // checkpoint-only
		{DLQTopic: topic, Partition: 1, Offset: 1, Outcome: OutcomeReplayed, EventID: "e1"},
		{DLQTopic: topic, Partition: 1, Next: 5},
		{DLQTopic: topic, Partition: 1, Next: 3}, // never backwards
		{DLQTopic: other, Partition: 0, Offset: 1, Outcome: OutcomeReplayed, EventID: "x1", Next: 9},
		{DLQTopic: other, Partition: 7, Offset: 3, Outcome: OutcomeUnreplayable, Next: 4},
	}
	for _, r := range steps {
		if err := s.MarkResolved(ctx, r); err != nil {
			t.Fatalf("MarkResolved(%+v): %v", r, err)
		}
	}
	if err := s.MarkResolved(ctx, Resolution{DLQTopic: topic, Partition: 0, Offset: 3, Outcome: "bogus", Next: 9}); err == nil {
		t.Error("an invalid outcome was accepted")
	}
	cps, err := s.Checkpoints(ctx, topic)
	if err != nil || !reflect.DeepEqual(cps, map[int32]int64{0: 1, 1: 5}) {
		t.Fatalf("Checkpoints = %v, %v; want {0:1 1:5} (the failed tx moved nothing)", cps, err)
	}
	for _, c := range []struct {
		p    int32
		from int64
		want map[int64]bool
	}{
		{0, 0, map[int64]bool{0: true, 2: true}}, // not the other topic's 0/1, not partition 1's offset 1
		{0, 1, map[int64]bool{2: true}},
		{0, 2, map[int64]bool{2: true}}, // from equal to a logged offset includes it
		{0, 3, map[int64]bool{}},
		{1, 0, map[int64]bool{1: true}},
	} {
		if got, err := s.Resolved(ctx, topic, c.p, c.from); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("Resolved(p%d, from %d) = %v, %v; want %v", c.p, c.from, got, err, c.want)
		}
	}
}

// B-DLQ2 AC5: Resolved returns parked offsets; a parked MarkResolved moves the checkpoint; Parked is newest first and
// drops unparked rows.
func TestParkedStore_Integration(t *testing.T) {
	topic := fmt.Sprintf("it.dlq.parked.%d", time.Now().UnixNano())
	s, ctx := NewPGStore(pgIT(t, topic)), context.Background()
	park := func(p int32, o int64, ev string, next int64) Resolution {
		return Resolution{DLQTopic: topic, Partition: p, Offset: o, Outcome: OutcomeParked, TargetTopic: "papers.downloaded", EventID: ev,
			PaperID: "9999.00001", ErrorType: "PdfParseError", Replays: int(o), Next: next}
	}
	for _, r := range []Resolution{
		{DLQTopic: topic, Partition: 0, Offset: 3, Outcome: OutcomeReplayed, EventID: "E1"},
		park(0, 5, "E1", 6), park(0, 7, "E1", 0), park(1, 2, "E2", 0), park(0, 5, "E1", 0), // the last: same record again, no error
	} {
		if err := s.MarkResolved(ctx, r); err != nil {
			t.Fatalf("MarkResolved(%+v): %v", r, err)
		}
	}
	cps, err := s.Checkpoints(ctx, topic)
	got0, err0 := s.Resolved(ctx, topic, 0, 0)
	got1, err1 := s.Resolved(ctx, topic, 1, 0)
	if err != nil || err0 != nil || err1 != nil || !reflect.DeepEqual(cps, map[int32]int64{0: 6}) ||
		!reflect.DeepEqual(got0, map[int64]bool{3: true, 5: true, 7: true}) || !reflect.DeepEqual(got1, map[int64]bool{2: true}) {
		t.Fatalf("Checkpoints %v (%v), Resolved p0 %v (%v), p1 %v (%v); want {0:6}, {3 5 7}, {2}", cps, err, got0, err0, got1, err1)
	}
	po := func(rows []ParkedRecord) (out []string) {
		for _, r := range rows {
			out = append(out, fmt.Sprintf("%d/%d %s", r.Partition, r.Offset, r.EventID))
		}
		return out
	}
	all, err := s.Parked(ctx, topic, "")
	e1, err1 := s.Parked(ctx, topic, "E1")
	if err != nil || err1 != nil || !reflect.DeepEqual(po(all), []string{"1/2 E2", "0/7 E1", "0/5 E1"}) || !reflect.DeepEqual(po(e1), []string{"0/7 E1", "0/5 E1"}) {
		t.Fatalf("Parked all %v (%v), E1 %v (%v); want newest first", po(all), err, po(e1), err1)
	}
	if r := e1[0]; r.PaperID != "9999.00001" || r.ErrorType != "PdfParseError" || r.Replays != 7 || r.TargetTopic != "papers.downloaded" || r.ParkedAt.IsZero() {
		t.Errorf("Parked row %+v, want every column read back", r)
	}
	if err := s.MarkUnparked(ctx, Resolution{DLQTopic: topic, Partition: 0, Offset: 7, TargetTopic: "papers.downloaded", EventID: "E1"}); err != nil {
		t.Fatal(err)
	}
	all, err = s.Parked(ctx, topic, "")
	got0, err0 = s.Resolved(ctx, topic, 0, 0)
	if err != nil || err0 != nil || !reflect.DeepEqual(po(all), []string{"1/2 E2"}) || !reflect.DeepEqual(got0, map[int64]bool{3: true, 5: true, 7: true}) {
		t.Errorf("after unpark: Parked %v (%v), Resolved p0 %v (%v); want only E2 parked, offsets still resolved", po(all), err, got0, err0)
	}
}

// B-DLQ2 AC5 + PM answer 1 (M1b, M2): the count honours unparked_at, and the unpark's own row counts as try 1 of N,
// so with N = 1 the next copy parks straight away (real Postgres store, fake Kafka).
func TestReplayCountUnpark_Integration(t *testing.T) {
	topic := fmt.Sprintf("it.dlq.count.%d", time.Now().UnixNano())
	s, ctx := NewPGStore(pgIT(t, topic)), context.Background()
	pgIT(t, topic+".other")
	rows := []Resolution{
		{DLQTopic: topic, Partition: 0, Offset: 0, Outcome: OutcomeReplayed, EventID: "E"},
		{DLQTopic: topic, Partition: 0, Offset: 1, Outcome: OutcomeReplayed, EventID: "E"},
		{DLQTopic: topic, Partition: 0, Offset: 2, Outcome: OutcomeReplayed, EventID: "E"},
		{DLQTopic: topic, Partition: 1, Offset: 0, Outcome: OutcomeReplayed, EventID: "F"},            // another event
		{DLQTopic: topic, Partition: 1, Offset: 1, Outcome: OutcomeUnreplayable},                      // not replayed
		{DLQTopic: topic + ".other", Partition: 0, Offset: 0, Outcome: OutcomeReplayed, EventID: "E"}, // another DLQ
		{DLQTopic: topic, Partition: 0, Offset: 3, Outcome: OutcomeParked, TargetTopic: "papers.downloaded", EventID: "E", Replays: 3, Next: 4},
	}
	for _, r := range rows {
		if err := s.MarkResolved(ctx, r); err != nil {
			t.Fatalf("MarkResolved(%+v): %v", r, err)
		}
	}
	if n, err := s.ReplayCount(ctx, topic, "E"); err != nil || n != 3 {
		t.Fatalf("ReplayCount before unpark = %d, %v; want 3", n, err)
	}
	// Another event's unpark here, and E's own unpark in another DLQ, must not restart E's count (X2, X3).
	for _, r := range []Resolution{
		{DLQTopic: topic, Partition: 1, Offset: 2, Outcome: OutcomeParked, TargetTopic: "papers.downloaded", EventID: "F", Replays: 1},
		{DLQTopic: topic + ".other", Partition: 0, Offset: 1, Outcome: OutcomeParked, TargetTopic: "papers.downloaded", EventID: "E", Replays: 1},
	} {
		if err := s.MarkResolved(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkUnparked(ctx, Resolution{DLQTopic: r.DLQTopic, Partition: r.Partition, Offset: r.Offset, EventID: r.EventID}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.ReplayCount(ctx, topic, "E"); err != nil || n != 3 {
			t.Fatalf("ReplayCount of E in %s after unparking %s in %s = %d, %v; want 3 (unchanged)", topic, r.EventID, r.DLQTopic, n, err)
		}
	}
	unpark := Resolution{DLQTopic: topic, Partition: 0, Offset: 3, TargetTopic: "papers.downloaded", EventID: "E"}
	if err := s.MarkUnparked(ctx, unpark); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReplayCount(ctx, topic, "E"); err != nil || n != 1 {
		t.Fatalf("ReplayCount after unpark = %d, %v; want 1 (the unpark's own row, try 1 of N; rows before unparked_at don't count)", n, err)
	}
	if err := s.MarkUnparked(ctx, unpark); err == nil || !strings.Contains(err.Error(), "no parked row left for event_id E") {
		t.Errorf("second MarkUnparked: %v, want an error (nothing left to unpark)", err)
	}
	r, pub := withEvent(dlqTopic(map[int32]string{0: "AAAAA"}), "E", 4), &fakePublisher{}
	res, err := NewManager(r, pub, s).Replay(ctx, topic, ReplayOptions{MaxReplays: 1})
	if err != nil || res.Parked != 1 || pub.calls != 0 || len(res.Items) != 1 || res.Items[0].Offset != 4 {
		t.Errorf("replay with N = 1 after the unpark: err %v, parked %d, %d publishes, items %+v; want 0/4 parked", err, res.Parked, pub.calls, res.Items)
	}
}

// B-DLQ2 AC3/AC5 (M6, integration half): when the checkpoint upsert fails, the parked row of the same MarkResolved is
// rolled back with it. A test trigger refuses checkpoint writes for this test's topics only.
func TestMarkParkedAtomic_Integration(t *testing.T) {
	topic := fmt.Sprintf("it.dlq.atomic.%d", time.Now().UnixNano())
	pool := pgIT(t, topic)
	s, ctx := NewPGStore(pool), context.Background()
	if _, err := pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION it_dlq_refuse_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.dlq_topic LIKE 'it.dlq.atomic.%' THEN RAISE EXCEPTION 'it: checkpoint write refused'; END IF; RETURN NEW; END $$;
		DROP TRIGGER IF EXISTS it_dlq_refuse_checkpoint ON dlq_replay_checkpoints;
		CREATE TRIGGER it_dlq_refuse_checkpoint BEFORE INSERT OR UPDATE ON dlq_replay_checkpoints
			FOR EACH ROW EXECUTE FUNCTION it_dlq_refuse_checkpoint();`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // runs before pgIT's cleanup closes the pool
		_, _ = pool.Exec(ctx, `DROP TRIGGER IF EXISTS it_dlq_refuse_checkpoint ON dlq_replay_checkpoints; DROP FUNCTION IF EXISTS it_dlq_refuse_checkpoint();`)
	})
	r := Resolution{DLQTopic: topic, Partition: 0, Offset: 0, Outcome: OutcomeParked, TargetTopic: "papers.downloaded", EventID: "E", Replays: 3, Next: 1}
	if err := s.MarkResolved(ctx, r); err == nil || !strings.Contains(err.Error(), "checkpoint write refused") {
		t.Fatalf("MarkResolved with a refused checkpoint: %v, want the trigger's error", err)
	}
	parked, err := s.Parked(ctx, topic, "")
	got, err2 := s.Resolved(ctx, topic, 0, 0)
	if err != nil || err2 != nil || len(parked) != 0 || len(got) != 0 {
		t.Fatalf("after the failed transaction: parked %v (%v), resolved %v (%v); want neither row", parked, err, got, err2)
	}
	r.Next = 0 // no checkpoint write: the same parked row now commits, so the trigger was the only failure
	if err := s.MarkResolved(ctx, r); err != nil {
		t.Fatal(err)
	}
	if parked, err := s.Parked(ctx, topic, ""); err != nil || len(parked) != 1 {
		t.Errorf("parked %v, %v; want the row", parked, err)
	}
}

// AC8: A holds the lock, B can't take it; after A's backend is terminated (a crash), B gets it; another topic locks at once.
func TestAdvisoryLock_Integration(t *testing.T) {
	topic := fmt.Sprintf("it.dlq.lock.%d", time.Now().UnixNano())
	a, b, ctx := NewPGStore(pgIT(t, topic)), NewPGStore(pgIT(t, topic)), context.Background()
	for i := 0; i < 2; i++ { // unlock releases: the other session gets the lock at once (and the lock lives on A's own connection)
		unlock, ok, _, err := a.TryLock(ctx, topic)
		if err != nil || !ok {
			t.Fatalf("round %d, A: ok %v, err %v; want the lock", i, ok, err)
		}
		unlock()
		unlockB, ok, holder, err := b.TryLock(ctx, topic)
		if err != nil || !ok {
			t.Fatalf("round %d, B right after A unlocked: ok %v, holder %q, err %v; want the lock", i, ok, holder, err)
		}
		unlockB()
	}
	unlockA, ok, _, err := a.TryLock(ctx, topic)
	if err != nil || !ok {
		t.Fatalf("A: ok %v, err %v; want the lock", ok, err)
	}
	defer unlockA()
	_, ok, holder, err := b.TryLock(ctx, topic)
	if err != nil || ok || !strings.HasPrefix(holder, "pid ") {
		t.Fatalf("B while A holds: ok %v, holder %q, err %v; want refused with the holder's pid", ok, holder, err)
	}
	unlockOther, ok, _, err := b.TryLock(ctx, topic+".other")
	if err != nil || !ok {
		t.Fatalf("B on another topic: ok %v, err %v; want the lock at once", ok, err)
	}
	unlockOther()
	var pid int
	if _, err := fmt.Sscanf(holder, "pid %d", &pid); err != nil {
		t.Fatal(err)
	}
	var killed bool
	if err := b.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&killed); err != nil || !killed {
		t.Fatalf("pg_terminate_backend(%d) = %v, %v", pid, killed, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		unlockB, ok, _, err := b.TryLock(ctx, topic)
		if err == nil && ok {
			t.Logf("TestAdvisoryLock: B got the lock after A's backend (pid %d) was terminated", pid)
			unlockB()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("B still refused 10 s after A's backend was terminated: ok %v, err %v", ok, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// AC3 on real Kafka + Postgres: 2N DLQ records over 2 partitions, --limit N twice, then the target topic holds each
// record's envelope once, in (partition, offset) order, and a third run publishes nothing.
func TestReplayResumes_Integration(t *testing.T) {
	if os.Getenv("KAFKA_BROKERS") == "" {
		t.Skip("KAFKA_BROKERS not set")
	}
	const n = 5
	stamp := time.Now().UnixNano()
	dlqT, target := fmt.Sprintf("it.dlq.replay.%d.dlq", stamp), fmt.Sprintf("it.dlq.replay.%d", stamp)
	st := NewPGStore(pgIT(t, dlqT))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	seeds := strings.Split(os.Getenv("KAFKA_BROKERS"), ",")
	cl, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	for topic, parts := range map[string]int32{dlqT: 2, target: 1} { // one target partition: consume order = publish order
		rt := kmsg.NewCreateTopicsRequestTopic()
		rt.Topic, rt.NumPartitions, rt.ReplicationFactor = topic, parts, 1
		req.Topics = append(req.Topics, rt)
	}
	req.TimeoutMillis = 30000
	if resp, err := req.RequestWith(ctx, cl); err != nil || len(resp.Topics) != 2 || kerr.ErrorForCode(resp.Topics[0].ErrorCode) != nil || kerr.ErrorForCode(resp.Topics[1].ErrorCode) != nil {
		t.Fatalf("create topics: %v %+v", err, resp)
	}
	var want []string
	for i := 0; i < 2*n; i++ {
		p := int32(0)
		if i >= n+1 { // n+1 records in partition 0, n-1 in partition 1
			p = 1
		}
		id := fmt.Sprintf("it-%d-%02d", stamp, i)
		want = append(want, id)
		v, _ := json.Marshal(events.DLQPayload{OriginalTopic: target, OriginalKey: "2401.000" + fmt.Sprint(i), ErrorType: "PdfParseError",
			OriginalValue: map[string]interface{}{"event_id": id, "event_type": target, "paper_id": "2401.000" + fmt.Sprint(i), "attempt": 3}})
		if err := cl.ProduceSync(ctx, &kgo.Record{Topic: dlqT, Partition: p, Value: v}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewKafkaReader(seeds)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	pub, err := kafka.NewProducer(seeds)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	m := NewManager(r, pub, st)
	for run, wantN := range []int{n, n, 0} {
		res, err := m.Replay(ctx, dlqT, ReplayOptions{Limit: n})
		if err != nil || res.Published != wantN {
			t.Fatalf("run %d: published %d, err %v; want %d", run+1, res.Published, err, wantN)
		}
	}
	cps, err := st.Checkpoints(ctx, dlqT)
	if err != nil || !reflect.DeepEqual(cps, map[int32]int64{0: n + 1, 1: n - 1}) {
		t.Errorf("checkpoints %v (%v), want High {0:%d 1:%d}", cps, err, n+1, n-1)
	}
	cons, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumeTopics(target), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cons.Close()
	var got []string
	for deadline, extra := time.Now().Add(30*time.Second), 0; time.Now().Before(deadline) && extra < 2; {
		if len(got) >= len(want) {
			extra++ // two more polls, so a duplicate publish would show up
		}
		pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
		cons.PollFetches(pctx).EachRecord(func(rec *kgo.Record) {
			var e events.EventEnvelope
			_ = json.Unmarshal(rec.Value, &e)
			got = append(got, e.EventID)
		})
		pcancel()
	}
	t.Logf("TestReplayResumes_Integration: target topic %s holds %d envelopes: %v", target, len(got), got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("target topic event_ids = %v, want %v (each once, in partition/offset order)", got, want)
	}
}
