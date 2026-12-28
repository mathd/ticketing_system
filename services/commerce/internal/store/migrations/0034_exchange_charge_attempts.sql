-- Another card after a refused exchange upgrade (ADR-039 §3d).
--
-- Payments keeps one operation for each charge key, and a refusal is its final result. With one key for each exchange, a
-- buyer whose card was declined could never pay with another one. `charge_attempt` is part of the key: Commerce adds 1
-- only after Payments recorded that the charge of the current attempt was refused, so at most one attempt can capture.
-- Attempt 0 keeps the key from before this migration.
--
-- An older binary always uses the key of attempt 0. For a higher attempt, that key is refused, so it cannot charge.
-- +goose Up
ALTER TABLE order_exchanges ADD COLUMN charge_attempt integer NOT NULL DEFAULT 0 CHECK (charge_attempt >= 0);
ALTER TABLE order_exchange_unwinds ADD COLUMN pre_charge_attempt integer NOT NULL DEFAULT 0 CHECK (pre_charge_attempt >= 0);

-- +goose Down
-- Without the attempt, nothing can derive the key of a captured charge, so its delta could not be refunded. The lock comes
-- first, so no writer can add an attempt between the check and the drop.
-- +goose StatementBegin
DO $$
BEGIN
  LOCK TABLE order_exchanges, order_exchange_unwinds IN ACCESS EXCLUSIVE MODE;
  IF EXISTS (SELECT 1 FROM order_exchanges WHERE charge_attempt > 0)
     OR EXISTS (SELECT 1 FROM order_exchange_unwinds WHERE pre_charge_attempt > 0) THEN
    RAISE EXCEPTION 'migration 0034 is irreversible while an exchange has a second charge attempt';
  END IF;
  ALTER TABLE order_exchanges DROP COLUMN charge_attempt;
  ALTER TABLE order_exchange_unwinds DROP COLUMN pre_charge_attempt;
END $$;
-- +goose StatementEnd
