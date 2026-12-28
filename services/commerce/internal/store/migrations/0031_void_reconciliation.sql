-- Outstanding comped-order voids get driven automatically (ADR-062, amendment of 2026-12-28).
--
-- A void owes the same two obligations as a refund: void the tickets, then return the capacity. Migration 0021
-- gave refunds a queue and a worker. Voids had neither, so an Access outage during a void left tickets that
-- still admitted until someone sent the void again.
--
-- The columns have the names and the meaning of 0021, because the same SQL serves both tables
-- (store.reversalQueue). Every void that is outstanding when this runs becomes due at once.
-- +goose Up
ALTER TABLE order_voids
    ADD COLUMN reversal_claim_id uuid,
    ADD COLUMN reversal_lease_until timestamptz,
    ADD COLUMN reversal_attempts integer NOT NULL DEFAULT 0 CHECK (reversal_attempts >= 0),
    ADD COLUMN reversal_next_attempt_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN reversal_parked_at timestamptz,
    ADD COLUMN reversal_last_error text,
    ADD CONSTRAINT order_voids_reversal_claim_shape CHECK (
        (reversal_claim_id IS NULL) = (reversal_lease_until IS NULL)
    );

CREATE INDEX order_voids_reversal_queue_idx
    ON order_voids (reversal_next_attempt_at, id)
    WHERE reversal_parked_at IS NULL
      AND (tickets_voided_at IS NULL OR capacity_returned_at IS NULL);

-- +goose Down
-- As in 0021: a rollback would unpark each void with a new retry budget and erase why it parked.
LOCK TABLE order_voids IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM order_voids
        WHERE reversal_parked_at IS NOT NULL
           OR reversal_attempts > 0
           OR reversal_last_error IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot roll back 0031: order voids have parked, failed or been retried';
    END IF;
END $$;
-- +goose StatementEnd
DROP INDEX order_voids_reversal_queue_idx;
ALTER TABLE order_voids DROP CONSTRAINT order_voids_reversal_claim_shape;
ALTER TABLE order_voids
    DROP COLUMN reversal_claim_id,
    DROP COLUMN reversal_lease_until,
    DROP COLUMN reversal_attempts,
    DROP COLUMN reversal_next_attempt_at,
    DROP COLUMN reversal_parked_at,
    DROP COLUMN reversal_last_error;
