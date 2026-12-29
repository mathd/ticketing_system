#!/usr/bin/env bash
# Sourced by scripts/smoke.sh, never executed. Post-suite section 1 of 3, part e2e:
# the payments journal checks (ADR-003).
# Needs: compose (from smoke.sh; it reads PROJECT and COMPOSE_FILES), and ROOT, which
# smoke.sh uses to find this file. smoke.sh sets the shell options and the EXIT trap.
. "$ROOT/scripts/smoke-tamper.sh"

# The live journal. Commerce continues to append facts: verify-journal reads one snapshot.
compose exec -T payments /app verify-concurrent-append
compose exec -T payments /app verify-journal

# Damage on a copy. DISABLE TRIGGER ALL, not USER: a system trigger holds the foreign key from
# settlement_entries to journal_entries (TKT-217), and it would refuse the DELETE.
tamper_copy payments
expect_clean_copy payments
expect_tamper_found payments "an edited entry hash" "invalid hash organizer=" \
  "ALTER TABLE journal_entries DISABLE TRIGGER ALL;
   UPDATE journal_entries SET entry_hash=decode(repeat('00',32),'hex')
     WHERE fact_id=(SELECT fact_id FROM journal_entries ORDER BY organizer_id,sequence LIMIT 1);"
# The deleted entry has a successor. Without one, the damage is a head mismatch and not a gap.
expect_tamper_found payments "a deleted entry" "journal sequence gap organizer=" \
  "ALTER TABLE journal_entries DISABLE TRIGGER ALL;
   DELETE FROM journal_entries WHERE sequence=1
     AND organizer_id=(SELECT organizer_id FROM journal_entries WHERE sequence=2 ORDER BY organizer_id LIMIT 1);"
expect_tamper_found payments "an edited chain head" "journal head mismatch organizer=" \
  "ALTER TABLE journal_heads DISABLE TRIGGER ALL;
   UPDATE journal_heads SET last_hash=decode(repeat('00',32),'hex');"
