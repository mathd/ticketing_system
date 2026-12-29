# Back office

Astro serves staff pages under `/admin/`. [Catalog](../../services/catalog/README.md)
authenticates staff. Back Office holds the [session](src/lib/session.ts).
For a new page, check [middleware](src/middleware.ts), the [request gate](src/lib/gate.ts)
and the [route and role table](src/lib/authorization.ts) together.

| Staff action | Page and server client | Scope to check |
|---|---|---|
| Author an event or edit a venue | [Event builder](src/pages/events/new.astro), [venue](<src/pages/venues/[id].astro>) → [Catalog](src/lib/catalog.ts) | Gateway routes, staff credential and organizer assertion for scoped writes |
| Edit a channel | [Channels](src/pages/channels.astro) → [channel form](src/lib/channel-form.ts) → Catalog | Keep the submitted revision on conflict per [ADR-080](../../docs/adr/ADR-080-channel-optimistic-revision.md). |
| Replace allocations | [Slot](<src/pages/slots/[id].astro>) → [allocation form](src/lib/allocation-form.ts) → [Inventory](src/lib/inventory.ts) | Send the session organizer, original revision and complete set. Omitting a row deletes it. |
| Refund or redeliver | [Order console](src/pages/orders.astro) → [order actions](src/lib/order-actions.ts) → [Commerce](src/lib/commerce.ts) or [Access](src/lib/access.ts) | Refunds carry the signed assertion. Redelivery sends the session organizer ID. Both use service-specific credentials. |

A page with a write form has its logic in `src/lib/<name>-page.ts`, for example [slot-page](src/lib/slot-page.ts). That function
takes the request and gives a redirect or the values to render. The `.astro` file sets the response and renders. Put new logic in
the function: `tsc` does not check an `.astro` file.

Check [upstream handling](src/lib/upstream.ts) before retrying a write. A redirect can leave
the outcome unknown under [ADR-088](../../docs/adr/ADR-088-backoffice-upstream-redirects.md).
See [service URLs](../../docs/configuration.md#back-office-staff-sign-in) and
[staff setup](../../docs/runbooks/staff-accounts.md).

For [French copy](src/lib/ui-strings.ts), keep the `fr` content key and use `fr-CA` for
display formatting under [ADR-089](../../docs/adr/ADR-089-quebec-french-typography-and-display-formatting.md).

Run `pnpm test` here, including [route coverage](test/authorization.test.ts).
For a changed write form, extend the [browser suite](../../test/browser/README.md)
and run `make browser` from the root.
