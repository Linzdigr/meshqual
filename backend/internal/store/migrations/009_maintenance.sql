-- One-off data repairs relayd runs at start-up, each once (store/repair.go).
CREATE TABLE IF NOT EXISTS maintenance (
    name    TEXT PRIMARY KEY,
    done_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
