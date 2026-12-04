-- Data for the attack monitor (internal/watch).
-- Cleartext payload header of each reception (destination and source hashes,
-- channel hash) and a scoped flood's transport code (its region).
ALTER TABLE observations ADD COLUMN IF NOT EXISTS payload_head BYTEA;
ALTER TABLE observations ADD COLUMN IF NOT EXISTS transport_code INTEGER;
CREATE INDEX IF NOT EXISTS observations_time_idx ON observations (time DESC);

-- Advert history: the first copy of each new advert of a node, and every
-- forged one (signature_ok false). Positions over time, replays (older),
-- clock resets.
CREATE TABLE IF NOT EXISTS adverts (
    time           TIMESTAMPTZ NOT NULL,
    key            BYTEA       NOT NULL,
    advert_ts      BIGINT      NOT NULL,
    name           TEXT,
    node_type      SMALLINT,
    latitude       DOUBLE PRECISION,
    longitude      DOUBLE PRECISION,
    clock_offset_s BIGINT,
    older          BOOLEAN     NOT NULL DEFAULT false,
    signature_ok   BOOLEAN     NOT NULL,
    observer_key   BYTEA,
    hops           SMALLINT,
    packet_hash    BYTEA
);
SELECT create_hypertable('adverts', 'time', chunk_time_interval => INTERVAL '7 days', if_not_exists => TRUE);
CREATE INDEX IF NOT EXISTS adverts_key_idx ON adverts (key, time DESC);
