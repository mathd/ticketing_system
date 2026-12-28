# ADR-061: How best-available seats are selected

Date: 2026-08-18

## Status

Accepted (TKT-81)

## Context

ADR-041 built a per-pool projection of seat adjacency so the orphan rule could be arbitrated
inside the deciding transaction, and closed by naming what it had *not* decided:

> **Bounded.** This ADR decides *arbitration*, not selection. Best-available seating (TKT-81)
> will need adjacency too and can read the same projection, but its relaxation rules are its
> own decision.

This is that decision. A buyer asks for *N seats together* and inventory must answer with
*which* N — choosing and claiming them in one transaction, because a selection made outside
the lock is advisory: two claimants would pick the same free run, or pick overlapping runs
and jointly strand what lay between them. That is the same failure ADR-010 exists to prevent
and ADR-041 restated for the orphan rule.

Three facts about the system constrain the answer before any design is considered.

**There is no seat rank data. Anywhere.** The story's acceptance criteria cite "the map's
adjacency/**rank** data (TKT-3 provides both)". Adjacency exists; rank does not, in either
catalog or inventory, and TKT-3 remains an unshaped Backlog epic. Every `rank` in the
codebase belongs to pricing- and fee-rule resolution (ADR-036, ADR-046, ADR-047). So
"best" cannot mean "most desirable" — there is no datum that would order seats by desirability
— and any design pretending otherwise would be inventing a product model inside an
engineering ticket.

**Adjacency is a linked list, and a linked list cannot be searched.** `seat_claim_adjacency`
stores, per seat, the identity of its left and right neighbour. That answers *"given these
seats, would anything be stranded?"* — arbitration's question — in a bounded number of index
lookups. It cannot answer *"find me four seats together"*: there is no head to start from, no
order to sort by, and migration 0011 deliberately added no second index, because at the time
nothing queried adjacency any other way.

**The claim path is the platform's most contended transaction.** Whatever selection costs, it
is paid while holding the pool row lock that serialises every claimant on that performance.
ADR-041 already rewrote `orphanedSeatsQuery` once for precisely this reason: its first version
scanned the whole pool under that lock.

## Possible Solutions

- **Option 1 — walk the linked list at claim time.** A recursive CTE from each
  `left_identity IS NULL` head, chasing pointers to reconstruct runs. Needs no new data, and
  puts a recursive query over an unindexed access pattern inside the lock — reintroducing
  exactly the O(map)-under-contention cost ADR-041 removed. It also needs a new index on
  `(pool_id, left_identity)` merely to *find* the heads, so it does not even avoid a schema
  change.

- **Option 2 — order by seat identity.** Free, and wrong. Identities are free text
  (`section/row/seat`), so lexical order puts `A/1/10` before `A/1/2`: a "contiguous run" of
  seats 1, 10, 11, 12 in a wide row. It would also silently join rows whose labels happen to
  sort adjacently.

- **Option 3 — call catalog for geometry at claim time.** ADR-041 rejected this for
  arbitration and every word of that rejection applies here: a synchronous cross-service call
  inside the transaction holding the pool lock queues every claimant for that performance
  behind catalog's latency and availability.

- **Option 4 — project the ordering catalog already sends (chosen).** Inventory's geometry
  fetch *already* reads each row's `position`, sorts by it, and derives neighbour edges — then
  discards the row and the position. Keep them: two columns on `seat_claim_adjacency`
  (`row_key`, `position`) and an index on `(pool_id, row_key, position)`. Selection becomes an
  ordered, bounded, index-served range scan, and contiguity becomes "consecutive positions
  within one row" — a statement SQL can group without recursion.

## Decision

**Option 4.** Best-available selects over projected `(row_key, position)` ordering, inside the
same transaction and pool lock as the claim.

### What "best available" means here, stated so it cannot be over-read

**The first legal run in projected order, within a bounded scan.** Precisely:

1. **Contiguous means consecutive positions in one row.** Rows and sections never connect —
   ADR-041's rule, unchanged and load-bearing: a run spanning two rows is a party seated
   across a gangway.
2. **Ordering is catalog's `position`, re-based to 1..n per row.** Catalog positions must
   ascend and be unique within a row but need *not* be contiguous — a row authored 10, 20, 30
   is legal spacing, not missing seats. Re-basing at derivation is what makes "adjacent in the
   row" and "consecutive positions" the same statement; carrying raw values through would read
   three neighbouring seats as three one-seat runs.

   **And the ordering must DESCRIBE THE EDGES, which is checked rather than assumed.** A
   projection carries two descriptions of one geometry: the edges say who sits beside whom, the
   positions say where each seat sits. Selection reads only the positions and arbitration reads
   only the edges, so nothing made them agree — and every check that existed (unique positions,
   reciprocal edges) was satisfied by a projection where they did not. Chain A-B-C-D-E-F-G with
   positions B=1, E=2, C=3 … sold **B and E as a two-seat run**; they are four seats apart, and
   the orphan filter agreed they were neighbours because it reasons in the same positional
   space. So within a row, positions run 1..N and the seat at position *i* names position *i-1*
   as its left and *i+1* as its right. Executed, not argued: that permutation was run and did
   commit before the rule existed.

   A structural consequence worth recording, because it makes a green suite misleading: with
   every row re-based to 1..N, a new row always restarts at position 1 — a decrease — while
   `row_number()` only increases, so the gaps-and-islands difference **cannot** repeat across a
   row boundary. The island `PARTITION BY row_key` and the window join's row predicate are
   therefore redundant given the re-basing, and no fixture can kill either. They stay because a
   future change to the island expression would make them load-bearing again, and the tests say
   plainly that they prove the *property* rather than those two predicates.
3. **`row_key` is the row's catalog UUID, not its label, and `row_rank` orders the rows.**
   Labels repeat across sections — "row A" exists in every one — so a label-keyed projection
   merges rows that do not touch. But a UUID sorts arbitrarily, so identity cannot double as
   order: the projection carries both, and `row_rank` counts rows across the map in catalog's
   own (section position, row position) order.

   Row order comes from the **declared** `(section position, row position)`, not from the order
   catalog's response happens to list rows in. That order is the producer's SQL rather than a
   contract this consumer can check, and inventory holds no geometry to notice the day it
   changes; the response carries both positions explicitly, and they are validated for presence,
   positivity and uniqueness before being trusted — the same fail-closed treatment every other
   field of that response already gets, and now warranted because they permanently decide a
   buyer-visible order.

   Keeping key and rank separate cost a review round. Ordering rows by `row_key` alone made *"the
   first run in projected order"* mean *"the first run in a row chosen by UUID"*, and **every
   store and handler test passed anyway**, because each supplies its own row keys and naturally
   picks names that sort the way its fixture reads. Only a real catalog publication hands
   inventory keys whose sort order has nothing to do with the venue's, so only the end-to-end
   tier could see it. A regression test now gives the first row a key that sorts last.
4. **This is an ordering, not a ranking.** A lower `row_key` is not a better seat. The system
   holds no seat-desirability data, and this ADR does not invent any. When real rank arrives
   (TKT-3, TKT-5) it becomes a new comparator ahead of this one; the shape of the query is
   where it would go.
5. **The scan is capped at `MaxBestAvailableScan` (400) seats in projected order.** So the
   answer is the first legal run *within that window*, and a refusal means "not within the
   window", never "nowhere in the house". This is stated in the OpenAPI description as well as
   here, because a caller who believes the stronger claim will read a refusal as a sellout.
6. **The cap bounds which seats are CANDIDATES, not what the rule may know.** The orphan
   predicate reads two positions past each end of the scanned window — its entire reach — so a
   window at the very edge is judged against real occupancy rather than against the absence of
   data. Those context seats are never selectable. The distinction cost a review round to
   learn: an earlier version judged a boundary flank using only the scanned set, treating
   *"I did not read that seat"* as *"that seat is taken"*, and refused legal runs. Failing safe
   is the right instinct about **granting** a stranding run; it is not a licence to refuse a
   legal one, and a test asserting the refusal made the defect look intentional.

### The relaxation rules (the story's AC2), explicit and deterministic

- **No party splitting.** If no single run of N exists, the request is **refused**, not split
  across rows. Splitting is a product decision with real revenue and real UX consequences
  (which party gets separated, by how much, with what consent), and nothing in this ticket
  establishes what the right answer is. Refusing is the reversible choice: a later ticket can
  add splitting behind an explicit request field, whereas silently splitting becomes the
  contract the moment a buyer receives it.
- **A run that would strand a seat is skipped, not refused.** On a pool with orphan prevention
  enabled, selection excludes any window whose placement would newly isolate a free seat, and
  moves on to the next candidate. The request is refused only when *every* candidate would
  strand one. Making the rule part of *eligibility* rather than a check *after* choosing is
  what stops best-available reporting "unavailable" about a map that still has legal runs in
  it.
- **Only NEWLY stranded seats count**, and a row end has one neighbour while a one-seat row has
  none. Both are ADR-041's rules, reused rather than restated — a seat already isolated by an
  earlier refund must not poison every later claim in its row.
- **Rule-off pools apply no orphan filter at all.** The venue turned it off deliberately.

### Idempotency covers the request, not the outcome

This is the one place best-available cannot copy the named-seat path. A seat hold fingerprints
the *seats*; a best-available request has none at the moment the key must be resolved. So the
fingerprint covers `(mode, organizer, slot, ticket type, seat_count, unit amount, currency)`,
and **a replay re-reads the seats from `claim_seats` rather than re-running selection**.
Re-selecting on replay would hand a retrying client a second run under a key it believes names
one hold — a silent double-sale, and the failure mode most specific to this endpoint.

The fingerprint carries a mode discriminator so a key spent on a named-seat hold conflicts here
rather than replaying.

**And a replay must answer with the original allocation or not at all.** Every seat the claim
named must still be live: partial liveness is a state to refuse, not one to interpret. A first
version of this guard checked only the fully-returned case, and a claim with one seat released
and the rest held would have replayed all of them — pinning a seat that may since have been
reallocated, and so either reporting an allocation the claim does not hold or provoking a
deterministic pin rejection that releases the seats it does.

**A claim whose seats have all been given back is spent, whatever its status says.**
`claims.status` and `claim_seats.released_at` are not coupled by the schema — the refund path
states this where it releases them — so a fully returned seated claim sits at `confirmed` with
every seat row released. Replaying onto it would re-pin seats that are free again and report a
false success, which is the reasoning the released and expired cases already apply; it answers
`ErrConflict` instead. This bites harder here than on the named-seat path, because the request
carries no seats and so offers nothing to cross-check the answer against — the replay simply
returned the original quantity with an empty seat set.

### Two refusal codes, and they must not be collapsed

- `best_available_unavailable` — this slot cannot seat a party of that size right now.
  **Retryable**; a smaller party may succeed. Offer fewer seats; do not report a sellout.
- `best_available_unsupported` — this slot has **no ordering projection**, so best-available
  will never succeed there for any size until the projection is repaired.

One is a property of the request, the other is an operational defect: re-provisioning with a valid
projection repairs it, except for a rule-off pool that fell back on invalid geometry, which has no
supported repair yet (TKT-499).
Answering both the same way makes a broken pool indistinguishable from a sold-out show to the
very people who could fix it — the same distinction ADR-041 drew when it kept
`orphan_prevention_enabled` separate from the projection so that "rule off" and "projection
missing" could never look alike. Neither code carries `seat_identities`: no seats were chosen,
and that field already carries two opposite meanings (requested-and-lost for `seat_taken`,
free-and-unrequested for `orphaned_seats`).

### Existing pools are upgraded by re-provisioning, not by a migration

The new columns are **nullable**, and NULL means "provisioned before ADR-061" — a
distinguishable state, which is what `best_available_unsupported` reports.

**There is no backfill, and that is a decision rather than an omission.** `position` could be
recovered by walking each list from its row-end head. `row_key` could not: the row's identity
was never projected, and any value synthesised in a migration (the head's identity, a hash, an
ordinal) would fail to match what the consumer derives on the next re-provision — leaving two
incompatible row namings in one projection, with nothing to report it. A recursive walk across
every rule-enabled pool inside ADR-008's 30-second migration bound is the smaller objection.

Repair runs through ADR-041's correction-wave machinery: re-emit, and inventory upgrades the
pool. Rule-on pools use schema 5. TKT-258 adds a separate rule-off wave that re-emits schema 4.
(The commands of both waves were deleted on 2026-12-28; see the amendment in ADR-041.)
Some rule-off maps cannot produce an inventory projection even though catalog permits their
publication: labels that differ only by trailing whitespace, and maps larger than
inventory's 8 MiB read limit. Maps with no seats were a third case. Catalog refuses to
publish a new one (TKT-318), but rows published before that remain. For these maps,
inventory keeps the seated pool
and its seat-map id, but provisions no adjacency rows when geometry validation fails. This
preserves named-seat inventory; best-available returns `best_available_unsupported` for that
pool. There is no supported repair for such a pool yet: a map edit creates a new version the
pool is not bound to (ADR-029), and a rerun of the wave reuses a consumed event id. TKT-499
owns the repair path.
Transport failures still retry without provisioning. Rule-on publications still terminate
on invalid geometry because their selection rule cannot work without the projection.
**That required changing the adjacency write,
and the change is deliberately asymmetric.** `ProvisionSeated` inserted adjacency with
`ON CONFLICT DO NOTHING`, which is right for a replay and wrong for an upgrade — the identical
trap the same function already documents one table up for the rule flag, where "the difference
is invisible from here, because both arrive as 'the pool already exists'". Under DO NOTHING a
correction wave is a silent no-op on every adjacency row and the pool stays unselectable for
ever while the wave reports success.

So the conflict clause now updates **`row_key`, `position`, and `row_rank`**, and deliberately
leaves `left_identity` and `right_identity` untouched. **A publication describing a *different* set is
refused outright** rather than merged: a column-wise merge across two generations would keep
rows the new set omits, add rows naming neighbours that were never updated to name them back,
and leave a projection neither input describes. ADR-029 already makes that unreachable through
the ordinary path — a published version is immutable and the pool refuses a different
`seat_map_id` — so the check is defence in depth against a catalog integrity violation, made
explicit because the failure it prevents is silent and lands on the correction-wave path. It
compares identities, edges, the row key **and the within-row position**: a publication carrying
the same chain with permuted position values would otherwise pass every other check and then
overwrite the ordering, so that two seats which are not neighbours could be returned as one
contiguous run.

**`row_rank` is deliberately excluded from that comparison**, and the asymmetry is load-bearing.
A rank only reorders whole rows against each other; contiguity is decided *within* a row by
position and row key, so no rank change can make two non-neighbours adjacent — it changes which
legal run is offered first, never whether a set of seats is a run. Comparing it would make the
arrival-order defect below **unrepairable**: a pool provisioned before that fix carries ranks the
corrected derivation does not reproduce, and the correction wave re-emitting that exact immutable
geometry would be refused on the one field it exists to repair. The edges are the substrate arbitration runs
on: a live claim was decided against them as they stood, and a later publication that rewrote
them would retroactively change what that decision meant. The ordering columns are additive,
read only by selection, and carry no such history. Changing that clause to update the edges as
well is not a cleanup; it is a different decision about immutability and belongs in its own ADR.

### What is bounded, and what is only probable

Two different guarantees, and conflating them would overstate the second.

**Hard:** `MaxBestAvailableScan` bounds the read to 400 projected rows *of one pool*,
regardless of plan. The pool scoping is structural; the cap is a literal `LIMIT` in the
statement.

**Planner-dependent:** that the read is an *ordered index scan* which terminates at the cap,
rather than a scan of the pool's whole projection followed by a sort. The index makes the good
plan available and the `LIMIT` makes it terminating, and with realistic statistics PostgreSQL
chooses it — but it is the planner's choice, and a statistics shift could still pick the sort.
The pinned plan test asserts the good plan under bound parameters at house scale. Under a
*generic* plan the same statement gets a bitmap scan plus a sort, because with no bound value
the row estimate is small enough that sorting looks cheaper; that is recorded here rather than
hidden, and it is why the cap exists as an independent second bound. Worst case is a sort of
one pool's projection, never of the map.

There is **no retry loop**, and its absence is the design rather than an oversight (the story's
"bounded retries"). Serialisation happens in the lock queue; by the time this transaction reads
the projection there is nothing left to race with, so a retry could only fire on a conflict that
cannot occur.

## Consequences

- **Positive.** Selection and claim cannot race — they are one statement sequence under one
  lock. Contiguity is real geometry, not string order. No cross-service call on the claim path.
  The orphan rule is honoured by construction rather than bolted on. Work under the lock is
  bounded by a constant, not by the size of the house.
- **Negative.** A pool without ordering metadata cannot use best-available.
  `best_available_unsupported` reports that missing projection separately from an
  unavailable party size.
- **Follow-up delivered in TKT-258.** Inventory now fetches geometry for schema-4 seated
  publications and keeps the existing schema-5 rule-on path. Both provision the ordering
  projection when the map's geometry is valid (a rule-off pool with invalid geometry falls back
  to no projection, TKT-258 D3), while `orphan_prevention_enabled` remains the only claim-rule
  switch. Catalog
  still emits the same schema-4 payload for rule-off maps. A one-shot correction wave adds
  ordering data to existing rule-off pools. No event schema or payload changed.
- **Negative.** Immutable ordering is duplicated per pool, alongside the adjacency ADR-041
  already duplicates, for the same reason and with the same trade.
- **Not covered.** Party splitting. Seat quality or price-tier preference in selection
  (needs TKT-3/TKT-5 data that does not exist). Accessible-seat pairing. Holding a run across
  several performances. Any notion of "best" that is not "first in projected order".
- **A caveat worth naming (ADR-021's discipline).** This is an honest-writer guarantee. The
  projection lives in inventory's database; anyone who can write there can make selection
  return whatever they like. It constrains buyers, not an adversary with database access.
