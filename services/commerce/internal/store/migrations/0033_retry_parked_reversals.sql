-- Give each parked reversal one more attempt (ADR-062 §2, amendment of 2026-12-28).
--
-- Until now, ten failed attempts parked a refund or an exchange also when the other service was only down. After an
-- outage of about 13 minutes the tickets of a refund stayed valid and nothing tried again. From now on only a refusal
-- parks a row.
--
-- The rows do not say which of the two parked them, and they do not need to: they keep their attempts, so a row that the
-- other service refuses parks again at its next attempt. A row that an outage parked finishes. order_voids has no parked
-- rows here, because 0031 adds its columns.
-- +goose Up
UPDATE order_refunds SET reversal_parked_at=NULL, reversal_next_attempt_at=now() WHERE reversal_parked_at IS NOT NULL;
UPDATE order_exchanges SET reversal_parked_at=NULL, reversal_next_attempt_at=now() WHERE reversal_parked_at IS NOT NULL;

-- +goose Down
-- Nothing to undo: an older binary parks such a row again after its next failed attempt.
SELECT 1;
