# Catalog

Catalog owns the offer, venue geometry, staff accounts and rule definitions.
Start at [main](cmd/catalog/main.go), the [OpenAPI source](api/openapi.yaml) and
[NewRouter](internal/api/server.go). Check the generated route wiring and the hand-mounted
internal routes when changing access.

| Task | Follow the change |
|---|---|
| Publish or close a slot | [Transitions](internal/api/server_transitions.go) → [transaction](internal/store/postgres_transitions.go) → [event builder](internal/events/events.go). Check grouped ownership under [ADR-018](../../docs/adr/ADR-018-catalog-slot-transition-concurrency.md). |
| Change a public read | [Handler](internal/api/server_public_read.go) → [cache](internal/api/public_read_cache.go) → [SQL](internal/store/postgres_public_read.go). Test the cold query under [ADR-019](../../docs/adr/ADR-019-catalog-read-path-scoping.md) and [write invalidation](internal/store/public_read_invalidation.go). |
| Edit a seat map | [Authoring](internal/api/server_seat_maps.go) → [versions and pins](internal/store/postgres_seat_maps.go). Re-resolve under the family lock per [ADR-029](../../docs/adr/ADR-029-seat-identity-pinning-contract.md). [Inventory](../inventory/README.md) owns the claim. |
| Resolve a unit price or fees | [Pricing](internal/api/pricing.go) and [fees](internal/api/fees.go) return rule results to [Commerce](../commerce/README.md), which composes the order total. |
| Change staff access | Trace [authentication](internal/api/staff.go), [write credentials](internal/api/write_credential.go) and [organizer assertions](internal/api/assertion.go) together with [Back Office](../../web/backoffice/README.md). |

For prices, fees and splits, [rule ranking](internal/store/rule_rank.go) compares candidates.
Each selector still decides eligibility and how many rules to return.
For publication repairs, [the CLI page loop](cmd/catalog/reemit_pages.go) advances its cursor
only after publishing the entire page. A retry starts from the beginning.

A performance publication goes to **both** Inventory and Access. Check the
[event consumers](../../docs/contracts.md#domain-events) and [wire fixtures](internal/events/wire_compat_test.go).

Run `go test -count=1 ./...` here. Catalog checks [operation coverage](internal/api/coverage_test.go)
in its API tests. From the root use `SMOKE_PARTS=services-rest make smoke` for PostgreSQL
and [publication smoke](../../smoke/catalog_publication_test.go) for delivery through the stack.
