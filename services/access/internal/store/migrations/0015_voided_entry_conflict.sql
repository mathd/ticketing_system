-- A pass that was refunded or exchanged before it entered on an offline scanner raises a revisable
-- policy conflict (ADR-025 §D2, amendment of 2026-12-28). The rule needs its own name in the state table.
--
-- The table is the diff state of one alarm stream, so it is small, and the new CHECK validates it in place.
-- +goose Up
ALTER TABLE pass_policy_conflicts DROP CONSTRAINT pass_policy_conflicts_rule_check;
ALTER TABLE pass_policy_conflicts ADD CONSTRAINT pass_policy_conflicts_rule_check
  CHECK (rule IN ('entry_limit_reached','exit_required','voided_entry'));

-- +goose Down
-- The old CHECK refuses a voided_entry row, so the rollback stops while one exists. The lock comes first, so no
-- writer can commit such a row between the validation and the end of the migration.
LOCK TABLE pass_policy_conflicts IN ACCESS EXCLUSIVE MODE;
ALTER TABLE pass_policy_conflicts DROP CONSTRAINT pass_policy_conflicts_rule_check;
ALTER TABLE pass_policy_conflicts ADD CONSTRAINT pass_policy_conflicts_rule_check
  CHECK (rule IN ('entry_limit_reached','exit_required'));
