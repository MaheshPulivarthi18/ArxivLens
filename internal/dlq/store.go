package dlq

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore is the Postgres Store (migrations 000004_dlq_replay and 000006_dlq_replay_parked; designs OPS-H7 Q1, Q4 and B-DLQ2).
type PGStore struct{ pool *pgxpool.Pool }

var _ Store = (*PGStore)(nil)

func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// lockKeySQL is the per-DLQ-topic advisory lock key: replays of different DLQs run in parallel.
const lockKeySQL = `hashtextextended('arxivlens.dlq.replay/' || $1, 0)`

// lockHolderSQL finds the session holding the key (a bigint key is split into classid/objid, objsubid 1).
const lockHolderSQL = `
	SELECT a.pid, coalesce(host(a.client_addr), 'local socket'), a.backend_start
	FROM (SELECT ` + lockKeySQL + ` AS k) key, pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
	WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
	  AND l.classid = ((key.k >> 32) & 4294967295)::oid AND l.objid = (key.k & 4294967295)::oid
	LIMIT 1`

// TryLock takes the session advisory lock on a connection taken out of the pool and kept until unlock, so the lock
// lives as long as the process and is released by Postgres when its session ends (crash, kill). Not acquired: holder
// names the other session, best effort.
func (s *PGStore) TryLock(ctx context.Context, dlqTopic string) (unlock func(), ok bool, holder string, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, "", fmt.Errorf("replay lock: acquire connection: %w", err)
	}
	// Bounds how long a network-partitioned holder keeps the lock (design Q4); best effort.
	_, _ = conn.Exec(ctx, `SET tcp_keepalives_idle = 30`)
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+lockKeySQL+`)`, dlqTopic).Scan(&ok); err != nil || !ok {
		if err == nil {
			var pid int
			var addr string
			var since time.Time
			if conn.QueryRow(ctx, lockHolderSQL, dlqTopic).Scan(&pid, &addr, &since) == nil {
				holder = fmt.Sprintf("pid %d on %s, since %s", pid, addr, since.UTC().Format(time.RFC3339))
			}
		}
		conn.Release()
		if err != nil {
			return nil, false, "", fmt.Errorf("replay lock: %w", err)
		}
		return nil, false, holder, nil
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(`+lockKeySQL+`)`, dlqTopic); err != nil {
			_ = conn.Conn().Close(ctx) // closing the session releases the lock; the pool drops the closed connection
		}
		conn.Release()
	}, true, "", nil
}

func (s *PGStore) Checkpoints(ctx context.Context, dlqTopic string) (map[int32]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT partition, next_offset FROM dlq_replay_checkpoints WHERE dlq_topic = $1`, dlqTopic)
	if err != nil {
		return nil, fmt.Errorf("read dlq_replay_checkpoints: %w", err)
	}
	out := map[int32]int64{}
	var p int32
	var next int64
	_, err = pgx.ForEachRow(rows, []any{&p, &next}, func() error { out[p] = next; return nil })
	if err != nil {
		return nil, fmt.Errorf("read dlq_replay_checkpoints: %w", err)
	}
	return out, nil
}

// Resolved: the union of logged and parked offsets (B-DLQ2 Q4). A parked offset stays resolved after an unpark.
func (s *PGStore) Resolved(ctx context.Context, dlqTopic string, p int32, from int64) (map[int64]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT dlq_offset FROM dlq_replay_log WHERE dlq_topic = $1 AND partition = $2 AND dlq_offset >= $3
		UNION SELECT dlq_offset FROM dlq_replay_parked WHERE dlq_topic = $1 AND partition = $2 AND dlq_offset >= $3`, dlqTopic, p, from)
	if err != nil {
		return nil, fmt.Errorf("read dlq_replay_log/dlq_replay_parked: %w", err)
	}
	out := map[int64]bool{}
	var o int64
	if _, err = pgx.ForEachRow(rows, []any{&o}, func() error { out[o] = true; return nil }); err != nil {
		return nil, fmt.Errorf("read dlq_replay_log/dlq_replay_parked: %w", err)
	}
	return out, nil
}

// MarkResolved: the log (or parked) row and the checkpoint move in one transaction; GREATEST never moves a checkpoint back.
func (s *PGStore) MarkResolved(ctx context.Context, r Resolution) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if r.Outcome == OutcomeParked {
			if _, err := tx.Exec(ctx, `
				INSERT INTO dlq_replay_parked (dlq_topic, partition, dlq_offset, event_id, target_topic, paper_id, error_type, replays)
				VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8)
				ON CONFLICT (dlq_topic, partition, dlq_offset) DO NOTHING`,
				r.DLQTopic, r.Partition, r.Offset, r.EventID, r.TargetTopic, r.PaperID, r.ErrorType, r.Replays); err != nil {
				return fmt.Errorf("write dlq_replay_parked: %w", err)
			}
		} else if r.Outcome != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO dlq_replay_log (dlq_topic, partition, dlq_offset, outcome, target_topic, event_id)
				VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''))
				ON CONFLICT (dlq_topic, partition, dlq_offset) DO NOTHING`,
				r.DLQTopic, r.Partition, r.Offset, r.Outcome, r.TargetTopic, r.EventID); err != nil {
				return fmt.Errorf("write dlq_replay_log: %w", err)
			}
		}
		if r.Next > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO dlq_replay_checkpoints (dlq_topic, partition, next_offset) VALUES ($1, $2, $3)
				ON CONFLICT (dlq_topic, partition) DO UPDATE SET
					next_offset = GREATEST(dlq_replay_checkpoints.next_offset, EXCLUDED.next_offset), updated_at = now()`,
				r.DLQTopic, r.Partition, r.Next); err != nil {
				return fmt.Errorf("write dlq_replay_checkpoints: %w", err)
			}
		}
		return nil
	})
}

// ReplayCount: the event's replayed rows since its last unpark (B-DLQ2 Q2). The unpark's own row shares the unpark
// transaction's now(), so >= counts it as try 1 of N.
func (s *PGStore) ReplayCount(ctx context.Context, dlqTopic, eventID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM dlq_replay_log l
		WHERE l.dlq_topic = $1 AND l.event_id = $2 AND l.outcome = 'replayed'
		  AND l.resolved_at >= coalesce((SELECT max(p.unparked_at) FROM dlq_replay_parked p
		                                 WHERE p.dlq_topic = $1 AND p.event_id = $2), '-infinity')`, dlqTopic, eventID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count dlq_replay_log: %w", err)
	}
	return n, nil
}

// Parked: the still-parked copies (unparked_at IS NULL) of eventID, or of every event when eventID is "", newest first.
func (s *PGStore) Parked(ctx context.Context, dlqTopic, eventID string) ([]ParkedRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT partition, dlq_offset, event_id, target_topic, coalesce(paper_id, ''), coalesce(error_type, ''), replays, parked_at
		FROM dlq_replay_parked
		WHERE dlq_topic = $1 AND unparked_at IS NULL AND ($2 = '' OR event_id = $2)
		ORDER BY parked_at DESC, partition DESC, dlq_offset DESC`, dlqTopic, eventID)
	if err != nil {
		return nil, fmt.Errorf("read dlq_replay_parked: %w", err)
	}
	var out []ParkedRecord
	var r ParkedRecord
	_, err = pgx.ForEachRow(rows, []any{&r.Partition, &r.Offset, &r.EventID, &r.TargetTopic, &r.PaperID, &r.ErrorType, &r.Replays, &r.ParkedAt},
		func() error { out = append(out, r); return nil })
	if err != nil {
		return nil, fmt.Errorf("read dlq_replay_parked: %w", err)
	}
	return out, nil
}

// MarkUnparked sets unparked_at on r.EventID's parked rows and writes r's replayed log row, in one transaction. It fails,
// writing nothing, when the event has no row left to unpark.
func (s *PGStore) MarkUnparked(ctx context.Context, r Resolution) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE dlq_replay_parked SET unparked_at = now()
			WHERE dlq_topic = $1 AND event_id = $2 AND unparked_at IS NULL`, r.DLQTopic, r.EventID)
		if err != nil {
			return fmt.Errorf("write dlq_replay_parked: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("no parked row left for event_id %s in %s", r.EventID, r.DLQTopic)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO dlq_replay_log (dlq_topic, partition, dlq_offset, outcome, target_topic, event_id)
			VALUES ($1, $2, $3, 'replayed', NULLIF($4, ''), $5)
			ON CONFLICT (dlq_topic, partition, dlq_offset) DO NOTHING`,
			r.DLQTopic, r.Partition, r.Offset, r.TargetTopic, r.EventID); err != nil {
			return fmt.Errorf("write dlq_replay_log: %w", err)
		}
		return nil
	})
}
