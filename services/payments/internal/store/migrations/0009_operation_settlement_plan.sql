-- ADR-048 §3f: the settlement plan of a payment operation, stored when the operation binds.
--
-- A provider can capture and lose the answer. Status resolution then proves the capture, and it needs the
-- plan to write the captured fact and its ledger lines. Migration 0005 stored only a digest, which can
-- compare two plans but cannot rebuild one.
--
-- The value is the resolved entries (store.SettlementEntry), not the request: the first bind decides them.
--
-- NULL means "bound before 0009, or by an older build". There is nothing to backfill from. A repeated
-- charge with the same digest fills it.

-- +goose Up
ALTER TABLE payment_operations ADD COLUMN settlement_plan jsonb;

-- +goose Down
-- Lock before the guard. Checking first leaves a window in which a plan commits between the check and the
-- DROP. Only an open operation counts: the ledger already has the lines of a captured one.
LOCK TABLE payment_operations IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM payment_operations WHERE status IS NULL AND settlement_plan IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot roll back 0009: unresolved payment operations have a stored settlement plan; resolve them first or roll forward';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE payment_operations DROP COLUMN settlement_plan;
