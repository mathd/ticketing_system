# Access

Access issues tickets, serves ticket bundles and decides connected admission.
[main](cmd/access/main.go) wires the workers. Match [OpenAPI](api/openapi.yaml) to
`registerRoutes` and scanner authentication in [server.go](internal/api/server.go).

| Task | Trace |
|---|---|
| Missing or replaced tickets | [Commerce events](../commerce/internal/events/events.go) → [issuer](internal/consumer/consumer.go) → [issuance](internal/store/postgres.go) or [exchange](internal/store/exchanges.go). See [event recovery](../../docs/runbooks/domain-events.md). |
| Wrong seat or local time | Follow [seat lookup](internal/consumer/seats.go) to Commerce and [time zones](internal/catalog/zones.go) to Catalog. |
| Ticket display or resend | Trace the [ticket credential](internal/ticket/token.go) and [QR image link](internal/api/qrlink.go) to [Storefront](../../web/storefront/README.md). For a resend, check the [staff guard](internal/api/redeliveries.go) before the [delivery client](internal/delivery/redelivery.go). |
| Wrong entry or exit result | [Catalog policy consumer](internal/consumer/policy.go) → [live scan](internal/store/scan.go). Compare [reconciliation](internal/store/reconcile.go) with the [scanner's local decision](../../web/scanner/README.md). Inspect the [voided feed](internal/api/voided_feed.go) for stale revocations. |

For both single tickets and passes, read [live admission](internal/store/live_admission.go).
Check refund and exchange facts under the ticket row lock before chain verification.
After a ticket switch, `notifySwitched` in the issuer needs a direct, complete HTTP 200
from Commerce to confirm the callback.

For lifecycle changes, start with [ADR-021](../../docs/adr/ADR-021-ticket-lifecycle-trail-integrity.md)
and the [runbook](../../docs/runbooks/ticket-lifecycle.md). Use
[appendLifecycle](internal/store/lifecycle.go). Preserve the [canonical byte tests](internal/lifecycle/canonical_test.go)
and the [coordinated rollback case](internal/store/lifecycle_smoke_test.go).

Run `go test -count=1 ./...` here. From the root run `SMOKE_PARTS=services-rest make smoke`
for database tests. Use [stack smoke](../../smoke/README.md) for broker delivery and
[Chrome](../../test/browser/README.md) for device behavior.
