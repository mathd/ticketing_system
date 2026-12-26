-- TKT-702 (ADR-032): the idempotency key that Stripe gets for the create of a payment operation.
--
-- The operation is identified by (organizer, idempotency_key), but all organizers share one Stripe
-- account. A new operation therefore stores a key that also names its organizer (store.ChargeKey),
-- and each create for that operation sends the stored value.
--
-- NULL means "bound before 0008, or by an older build: send idempotency_key". Stripe may already
-- have a create under that raw key, so another key could take the money a second time. Nothing may
-- fill a NULL: no backfill, no default, no later write.

-- +goose Up
ALTER TABLE payment_operations ADD COLUMN provider_idempotency_key text;

-- +goose Down
-- Lock before the guard. Checking first leaves a window in which a key commits between the check
-- and the DROP. A resolved operation counts too: the key is the only record of what Stripe got.
LOCK TABLE payment_operations IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM payment_operations WHERE provider_idempotency_key IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot roll back 0008: payment operations have a stored provider key; roll forward instead';
  END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE payment_operations DROP COLUMN provider_idempotency_key;
