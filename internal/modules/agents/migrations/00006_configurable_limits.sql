-- +goose NO TRANSACTION
-- +goose Up

-- Text limits for client, title, reason, uncertainties and event body are now
-- configured through SHELF_AGENT_* variables and enforced in Go. SQLite cannot
-- drop CHECK constraints in place, so rebuild the three tables while foreign
-- keys are off and preserve autoincrement sequences and indexes.
PRAGMA foreign_keys = OFF;
BEGIN;

CREATE TABLE agents_runs_new (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    connection_id INTEGER NOT NULL REFERENCES agents_connections (id),
    client        TEXT NOT NULL DEFAULT '',
    started_at    TEXT NOT NULL,
    last_seen_at  TEXT NOT NULL
) STRICT;
INSERT INTO agents_runs_new (id, connection_id, client, started_at, last_seen_at)
    SELECT id, connection_id, client, started_at, last_seen_at FROM agents_runs;
DELETE FROM sqlite_sequence WHERE name = 'agents_runs_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'agents_runs_new', seq FROM sqlite_sequence WHERE name = 'agents_runs';
DROP TABLE agents_runs;
ALTER TABLE agents_runs_new RENAME TO agents_runs;
CREATE INDEX agents_runs_conn_started ON agents_runs (connection_id, started_at);

CREATE TABLE agents_revisions_new (
    proposal_id   INTEGER NOT NULL REFERENCES agents_proposals (id) ON DELETE CASCADE,
    revision      INTEGER NOT NULL,
    author_kind   TEXT NOT NULL CHECK (author_kind IN ('agent', 'user')),
    connection_id INTEGER,
    run_id        INTEGER,
    author_id     TEXT NOT NULL,
    author        TEXT NOT NULL,
    title         TEXT NOT NULL,
    reason        TEXT NOT NULL,
    uncertainties TEXT NOT NULL DEFAULT '',
    confidence    INTEGER CHECK (confidence BETWEEN 0 AND 100),
    evidence      TEXT NOT NULL DEFAULT '[]',
    base          TEXT NOT NULL,
    ops           TEXT NOT NULL,
    preview       TEXT NOT NULL,
    op_digests    TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (proposal_id, revision)
) STRICT;
INSERT INTO agents_revisions_new (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, confidence, evidence, base, ops, preview, op_digests, created_at)
    SELECT proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, confidence, evidence, base, ops, preview, op_digests, created_at FROM agents_revisions;
DROP TABLE agents_revisions;
ALTER TABLE agents_revisions_new RENAME TO agents_revisions;

CREATE TABLE agents_events_new (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    at            TEXT NOT NULL,
    kind          TEXT NOT NULL,
    proposal_id   INTEGER REFERENCES agents_proposals (id) ON DELETE CASCADE,
    revision      INTEGER,
    acceptance_id INTEGER,
    memory_id     INTEGER,
    actor_kind    TEXT NOT NULL CHECK (actor_kind IN ('user', 'agent', 'system')),
    actor_id      TEXT NOT NULL,
    actor         TEXT NOT NULL,
    connection_id INTEGER,
    run_id        INTEGER,
    body          TEXT NOT NULL DEFAULT '',
    data          TEXT NOT NULL DEFAULT '{}'
) STRICT;
INSERT INTO agents_events_new (id, at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor, connection_id, run_id, body, data)
    SELECT id, at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor, connection_id, run_id, body, data FROM agents_events;
DELETE FROM sqlite_sequence WHERE name = 'agents_events_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'agents_events_new', seq FROM sqlite_sequence WHERE name = 'agents_events';
DROP TABLE agents_events;
ALTER TABLE agents_events_new RENAME TO agents_events;
CREATE INDEX agents_events_proposal ON agents_events (proposal_id, id);

COMMIT;
PRAGMA foreign_keys = ON;

-- +goose Down
-- Refuse rollback before changing schema or disabling foreign keys if any row
-- exceeds the old CHECK limits, so historical text is never silently truncated.
CREATE TEMP TABLE IF NOT EXISTS agents_down_check (ok INTEGER NOT NULL CHECK (ok = 1)) STRICT;
INSERT INTO agents_down_check (ok)
    SELECT 0 FROM agents_runs WHERE length(client) > 200
    UNION ALL SELECT 0 FROM agents_revisions WHERE length(title) > 200 OR length(reason) > 4000 OR length(uncertainties) > 2000
    UNION ALL SELECT 0 FROM agents_events WHERE length(body) > 4000;
DROP TABLE temp.agents_down_check;

PRAGMA foreign_keys = OFF;
BEGIN;

CREATE TABLE agents_runs_new (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    connection_id INTEGER NOT NULL REFERENCES agents_connections (id),
    client        TEXT NOT NULL DEFAULT '' CHECK (length(client) <= 200),
    started_at    TEXT NOT NULL,
    last_seen_at  TEXT NOT NULL
) STRICT;
INSERT INTO agents_runs_new (id, connection_id, client, started_at, last_seen_at)
    SELECT id, connection_id, client, started_at, last_seen_at FROM agents_runs;
DELETE FROM sqlite_sequence WHERE name = 'agents_runs_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'agents_runs_new', seq FROM sqlite_sequence WHERE name = 'agents_runs';
DROP TABLE agents_runs;
ALTER TABLE agents_runs_new RENAME TO agents_runs;
CREATE INDEX agents_runs_conn_started ON agents_runs (connection_id, started_at);

CREATE TABLE agents_revisions_new (
    proposal_id   INTEGER NOT NULL REFERENCES agents_proposals (id) ON DELETE CASCADE,
    revision      INTEGER NOT NULL,
    author_kind   TEXT NOT NULL CHECK (author_kind IN ('agent', 'user')),
    connection_id INTEGER,
    run_id        INTEGER,
    author_id     TEXT NOT NULL,
    author        TEXT NOT NULL,
    title         TEXT NOT NULL CHECK (length(title) <= 200),
    reason        TEXT NOT NULL CHECK (length(reason) <= 4000),
    uncertainties TEXT NOT NULL DEFAULT '' CHECK (length(uncertainties) <= 2000),
    confidence    INTEGER CHECK (confidence BETWEEN 0 AND 100),
    evidence      TEXT NOT NULL DEFAULT '[]',
    base          TEXT NOT NULL,
    ops           TEXT NOT NULL,
    preview       TEXT NOT NULL,
    op_digests    TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (proposal_id, revision)
) STRICT;
INSERT INTO agents_revisions_new (proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, confidence, evidence, base, ops, preview, op_digests, created_at)
    SELECT proposal_id, revision, author_kind, connection_id, run_id, author_id, author, title, reason, uncertainties, confidence, evidence, base, ops, preview, op_digests, created_at FROM agents_revisions;
DROP TABLE agents_revisions;
ALTER TABLE agents_revisions_new RENAME TO agents_revisions;

CREATE TABLE agents_events_new (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    at            TEXT NOT NULL,
    kind          TEXT NOT NULL,
    proposal_id   INTEGER REFERENCES agents_proposals (id) ON DELETE CASCADE,
    revision      INTEGER,
    acceptance_id INTEGER,
    memory_id     INTEGER,
    actor_kind    TEXT NOT NULL CHECK (actor_kind IN ('user', 'agent', 'system')),
    actor_id      TEXT NOT NULL,
    actor         TEXT NOT NULL,
    connection_id INTEGER,
    run_id        INTEGER,
    body          TEXT NOT NULL DEFAULT '' CHECK (length(body) <= 4000),
    data          TEXT NOT NULL DEFAULT '{}'
) STRICT;
INSERT INTO agents_events_new (id, at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor, connection_id, run_id, body, data)
    SELECT id, at, kind, proposal_id, revision, acceptance_id, memory_id, actor_kind, actor_id, actor, connection_id, run_id, body, data FROM agents_events;
DELETE FROM sqlite_sequence WHERE name = 'agents_events_new';
INSERT INTO sqlite_sequence (name, seq) SELECT 'agents_events_new', seq FROM sqlite_sequence WHERE name = 'agents_events';
DROP TABLE agents_events;
ALTER TABLE agents_events_new RENAME TO agents_events;
CREATE INDEX agents_events_proposal ON agents_events (proposal_id, id);

COMMIT;
PRAGMA foreign_keys = ON;
