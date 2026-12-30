# Inventory

Inventory owns admission capacity and claims. Start at [main](cmd/inventory/main.go),
[OpenAPI](api/openapi.yaml) and the [router](internal/api/server.go).
For a wrong availability count, first distinguish a stale display from a failed claim.

| Symptom or change | Trace |
|---|---|
| A published slot is missing | [Catalog consumer](internal/consumer/consumer.go) → [Catalog reads](internal/consumer/catalog.go) → `Provision` or `ProvisionSeated`. For closures check [offering state](internal/store/offering.go). Check [quarantine and parking](../../docs/runbooks/domain-events.md) before replay. |
| A count or seat looks stale | [Availability](internal/availability/cache.go), [seat occupancy](internal/seatoccupancy/cache.go) and [invalidation](internal/store/availability_invalidation.go) |
| A hold succeeds or fails unexpectedly | `CreateHold` and `Transition` in [store.go](internal/store/store.go). Check the pool lock and live claims under [ADR-010](../../docs/adr/ADR-010-postgres-claim-transaction.md). |
| An assigned or best-available seat fails | [Seat selection](internal/store/seat_holds.go) → `finishSeatHold` in the router → [Catalog pins](../catalog/README.md). A committed hold can still need a pin retry. See [ADR-031](../../docs/adr/ADR-031-seat-claim-pin-coordination.md). |
| Staff change the pool | [Capacity](internal/store/capacity.go), [channel allocations](internal/store/channel_allocations.go), [operational holds](internal/store/operational.go) and [group reservations](internal/store/reservations.go) |

On a seated retry, trace the stored claim through `expireSeatedReplay` and `finishSeatHold`.
A 409 `hold_spent` ends use of that hold. A 503 `pin_unavailable` calls for a retry with the
same key. For capacity cuts, check `reconcileCapacity`. An elapsed claim can still be stored
as `held`, so the cut can remain pending under [ADR-026](../../docs/adr/ADR-026-inventory-capacity-adjustment-clamp.md).

For GA holds, `CreateHold` checks the idempotency key under the pool lock. The lookup must
use the organizer and key in `claims_public_idempotency` for public requests or the organizer,
reseller and key in `claims_reseller_idempotency` for partner requests. Both exclude staff
claims. A generic PostgreSQL plan must use the matching partial index even for a new key.

Check direct public holds and internal calls from [Commerce](../commerce/README.md) when
changing entitlement or price inputs. Use the [inventory runbook](../../docs/runbooks/inventory.md)
for pin reconciliation and claim history.

Run `go test -count=1 ./...` here for [availability](internal/api/availability_cache_test.go)
and [seat display](internal/api/seat_occupancy_cache_test.go). From the root run
`SMOKE_PARTS=services-inventory make smoke` for [seat exclusion](internal/store/seat_claims_smoke_test.go),
[pin retries](internal/api/seat_handler_smoke_test.go) and [pending cuts](internal/store/capacity_reconcile_smoke_test.go)
against PostgreSQL.
The [GA contention test](../../smoke/inventory_contention_test.go) runs in
[stack smoke](../../smoke/README.md), outside that service part.
