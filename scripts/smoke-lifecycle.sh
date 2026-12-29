#!/usr/bin/env bash
# Sourced by scripts/smoke.sh, never executed. Post-suite section 2 of 3, part e2e:
# the ticket lifecycle trail checks (ADR-021).
# Needs: compose (from smoke.sh; it reads PROJECT and COMPOSE_FILES), and ROOT, which
# smoke.sh uses to find this file. smoke.sh sets the shell options and the EXIT trap.
. "$ROOT/scripts/smoke-tamper.sh"

# What this proves, in the terms of ADR-021 §The trust boundary: modification and insertion are
# evident against an adversary who cannot sign the chain again. A coordinated rollback (a head
# reverted together with the checkpoint suffix that committed it) verifies CLEAN. That is a known
# gap until TKT-11, and TestVerifyLifecycleAcceptsACoordinatedRollback in the store suite pins it.

# The live trail. Access continues to write: verify-lifecycle reads one snapshot.
compose exec -T access /app verify-lifecycle

# Damage on a copy. Production triggers are DDL and an adversary can remove them (ADR-021 §Context),
# so each case disables them first.
tamper_copy access
expect_clean_copy access
expect_tamper_found access "edited entry hashes" "entry hash mismatch on ticket" \
  "ALTER TABLE lifecycle_event_integrity DISABLE TRIGGER ALL;
   UPDATE lifecycle_event_integrity SET entry_hash=decode(repeat('00',32),'hex') WHERE sequence=1;"
# The last row of a ticket. A deleted row that has a successor is a sequence gap instead.
expect_tamper_found access "a deleted integrity row" "has no integrity row" \
  "ALTER TABLE lifecycle_event_integrity DISABLE TRIGGER ALL;
   DELETE FROM lifecycle_event_integrity
     WHERE event_id=(SELECT event_id FROM lifecycle_event_integrity ORDER BY sequence DESC,event_id LIMIT 1);"
expect_tamper_found access "edited chain heads" "head mismatch on ticket" \
  "ALTER TABLE lifecycle_heads DISABLE TRIGGER ALL;
   UPDATE lifecycle_heads SET last_hash=decode(repeat('11',32),'hex');"
expect_tamper_found access "heads under an unknown signing key" 'unknown lifecycle key id "access-lifecycle/attacker"' \
  "ALTER TABLE lifecycle_heads DISABLE TRIGGER ALL;
   UPDATE lifecycle_heads SET key_id='access-lifecycle/attacker';"
expect_tamper_found access "edited checkpoint roots" "does not match its leaves" \
  "ALTER TABLE lifecycle_checkpoints DISABLE TRIGGER ALL;
   UPDATE lifecycle_checkpoints SET root=decode(repeat('22',32),'hex');"
