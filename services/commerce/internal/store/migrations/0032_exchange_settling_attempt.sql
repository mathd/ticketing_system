-- The time of the LAST settlement attempt of an exchange (ADR-067, amendment of 2026-12-28).
--
-- `settling_at` (0024) keeps the first attempt, which is what an operator reads. The unwind also used it to decide
-- that no attempt can still be at the provider, so every retry later than the grace window had no protection: an
-- unwind could delete the exchange while the retry charged the buyer.
--
-- No backfill. For a row that an older binary marked, the unwind uses `settling_at`. An older binary does not write this
-- column, so its late retries have no protection until it stops.
-- +goose Up
ALTER TABLE order_exchanges ADD COLUMN settling_attempted_at timestamptz;

-- +goose Down
ALTER TABLE order_exchanges DROP COLUMN settling_attempted_at;
