-- ADR-016, amendment of 2026-12-28: the backlog gauges read every unpublished event on each metrics export.
--
-- completion_outbox keeps one row for each completed order, and completion_outbox_claimable_idx leaves out the
-- dead-lettered rows. Without this index the read scans the whole table.
--
-- Plain CREATE INDEX: ADR-020 still rejects CONCURRENTLY. The build stops order completion while it scans the table.

-- +goose Up
CREATE INDEX completion_outbox_unpublished_idx ON completion_outbox (created_at) WHERE published_at IS NULL;

-- +goose Down
DROP INDEX completion_outbox_unpublished_idx;
