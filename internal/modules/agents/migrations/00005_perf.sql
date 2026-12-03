-- +goose Up

-- Covering index for proposal kind filtering (tag vs cover) without unpacking
-- revision JSON via json_each.
CREATE INDEX agents_ops_proposal_type ON agents_ops (proposal_id, type, decision);

-- Index for latest-run lookup per connection on /api/inbox/connections.
CREATE INDEX agents_runs_conn_started ON agents_runs (connection_id, started_at);

-- +goose Down
DROP INDEX agents_runs_conn_started;
DROP INDEX agents_ops_proposal_type;
