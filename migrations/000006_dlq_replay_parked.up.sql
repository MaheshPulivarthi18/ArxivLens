-- B-DLQ2: `dlq replay` parks an event that keeps coming back to the DLQ (design B-DLQ2 Q2-Q4). One row per parked DLQ
-- record: replay found that its event_id had already been replayed `replays` times (>= --max-replays) since its last
-- unpark, so it resolved the record without publishing it. A parked offset counts as resolved for the checkpoint.
-- `dlq unpark` sets unparked_at on the event's rows and publishes its newest parked copy once; the replay count then
-- restarts at unparked_at. Additive only: dlq_replay_log (and its outcome CHECK) is unchanged, it only gains an index for
-- the per-event count. Reset a DLQ: DELETE FROM dlq_replay_log, dlq_replay_checkpoints and dlq_replay_parked WHERE dlq_topic = $1.
-- IF NOT EXISTS: `arxivlens migrate` re-applies every *.up.sql in order.
CREATE TABLE IF NOT EXISTS dlq_replay_parked (
    dlq_topic    TEXT NOT NULL,
    partition    INT NOT NULL,
    dlq_offset   BIGINT NOT NULL,
    event_id     TEXT NOT NULL,
    target_topic TEXT NOT NULL,
    paper_id     TEXT,
    error_type   TEXT,
    replays      INT NOT NULL,
    parked_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    unparked_at  TIMESTAMPTZ,
    PRIMARY KEY (dlq_topic, partition, dlq_offset)
);

CREATE INDEX IF NOT EXISTS dlq_replay_parked_event_idx ON dlq_replay_parked (dlq_topic, event_id);
CREATE INDEX IF NOT EXISTS dlq_replay_log_event_idx ON dlq_replay_log (dlq_topic, event_id);
