-- +goose Up
-- TKT-661 (ADR-016, ADR-069): Payments refused the payment token before any provider effect.
-- `invalid_instrument` is the recorded outcome of that order while its hold is released, and its
-- final status after that. The status is terminal, so orders_recovery_claimable_idx is unchanged.
--
-- Each ALTER takes ACCESS EXCLUSIVE on orders until the commit, and each ADD reads the table once.
ALTER TABLE orders DROP CONSTRAINT orders_terminal_outcome_check;
ALTER TABLE orders ADD CONSTRAINT orders_terminal_outcome_check
  CHECK (terminal_outcome IN ('declined','timeout','not_attempted','no_side_effect','invalid_instrument'));

ALTER TABLE orders DROP CONSTRAINT orders_status_check;
ALTER TABLE orders ADD CONSTRAINT orders_status_check CHECK (
  status IN ('created','payment_unknown','confirmation_pending','release_pending',
             'completed','declined','timeout','reconciliation_required','refunded','invalid_instrument')
);

-- +goose Down
-- The older vocabulary has no value for this evidence, so a rollback refuses it instead of
-- translating it. A row written after this check fails the restored CHECK, and the transaction
-- rolls back.
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM orders WHERE status='invalid_instrument' OR terminal_outcome='invalid_instrument') THEN
    RAISE EXCEPTION 'cannot roll back 0029: rows carry invalid_instrument evidence';
  END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE orders DROP CONSTRAINT orders_status_check;
ALTER TABLE orders ADD CONSTRAINT orders_status_check CHECK (
  status IN ('created','payment_unknown','confirmation_pending','release_pending',
             'completed','declined','timeout','reconciliation_required','refunded')
);
ALTER TABLE orders DROP CONSTRAINT orders_terminal_outcome_check;
ALTER TABLE orders ADD CONSTRAINT orders_terminal_outcome_check
  CHECK (terminal_outcome IN ('declined','timeout','not_attempted','no_side_effect'));
