-- The table that github.com/gocopper/pkg/cjobs keeps its jobs in. Copy this file into your app's
-- migrations folder under the next free number, for example migrations/0002_cjobs.sql.

-- +migrate Up
CREATE TABLE cjobs_jobs (
    id               TEXT PRIMARY KEY,
    kind             TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('waiting', 'running', 'done', 'failed', 'cancelled')),
    payload          JSON NOT NULL,
    key              TEXT,
    record           TEXT,
    tries            INTEGER NOT NULL DEFAULT 0,
    max_tries        INTEGER,
    last_error       TEXT,
    start_at         TIMESTAMPTZ NOT NULL,
    claim_id         TEXT,
    claim_until      TIMESTAMPTZ,
    stopping         BOOLEAN NOT NULL DEFAULT FALSE,
    cancel_requested BOOLEAN NOT NULL DEFAULT FALSE,
    replaced         BOOLEAN NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ NOT NULL,
    updated_at       TIMESTAMPTZ NOT NULL,
    started_at       TIMESTAMPTZ,
    ended_at         TIMESTAMPTZ
);

-- Picking the next job, counting a kind's running jobs, and finding claims that ran out.
CREATE INDEX cjobs_jobs_next ON cjobs_jobs (kind, start_at) WHERE state = 'waiting';
CREATE INDEX cjobs_jobs_running ON cjobs_jobs (kind) WHERE state = 'running';

-- At most one job waits, and at most one runs, for each key of a kind.
CREATE UNIQUE INDEX cjobs_jobs_waiting_key ON cjobs_jobs (kind, key) WHERE state = 'waiting' AND key IS NOT NULL;
CREATE UNIQUE INDEX cjobs_jobs_running_key ON cjobs_jobs (kind, key) WHERE state = 'running' AND key IS NOT NULL;

-- Listing jobs, newest first.
CREATE INDEX cjobs_jobs_by_state ON cjobs_jobs (state, created_at);
CREATE INDEX cjobs_jobs_by_kind ON cjobs_jobs (kind, created_at);
CREATE INDEX cjobs_jobs_by_record ON cjobs_jobs (record, created_at) WHERE record IS NOT NULL;

-- +migrate Down
DROP TABLE cjobs_jobs;
