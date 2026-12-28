# Documentation review, 2026-12-28

Initial review at `3c15d858`. The final pass covers the documentation changes against
`6823d10a4257a79f222a3c77013dbda8cc0996da` after integrating 86 commits from main.

## Findings and corrections

The recurring design problem was the distance between a task and its implementation.
The central map described ownership, but an agent still had to discover which handler,
worker, client and test enforced a decision. Some summaries also mixed planned scope with
implemented behavior. Keep the rules in the central documents. Use the [module guides](../../README.md#layout)
to locate the code and tests that apply them.

| Finding | Evidence and correction |
|---|---|
| Only Scanner had a guide among the eleven workspace modules. | Cross-checked [Go](../../go.work) and [pnpm](../../pnpm-workspace.yaml). Added the ten missing guides and a separate [browser guide](../../test/browser/README.md). |
| The design summary called all events identifier-only and the diagram omitted a consumer. | [Catalog](../../services/catalog/internal/events/events.go) includes capacity and re-entry policy. [Access](../../services/access/internal/consumer/policy.go) and Inventory read the publication. The [contract map](../contracts.md#domain-events) now shows both paths and the exchange event. |
| The architecture implied that every scoped staff call carried a signed assertion. | Compared the four [Back Office clients](../../web/backoffice/src/lib/). The [call map](../architecture.md#synchronous-service-calls) distinguishes assertions from organizer IDs taken from the session. |
| The roadmap could imply buyer-initiated refunds and exchanges. | The [ticket page](<../../web/storefront/src/pages/[locale]/tickets/[orderRef].astro>) displays validity. [Commerce](../../services/commerce/internal/api/server.go) mounts the operations internally. The [roadmap](../ROADMAP.md) now separates these responsibilities. |
| Recovery guidance relied on a six-delivery alert and treated switch failures alike. | Checked the [durable](../../deploy/nats/consumers/access-ticket-issuer.json), [handler](../../services/access/internal/consumer/consumer.go) and [tests](../../services/access/internal/consumer/consumer_test.go). The [runbook](../runbooks/domain-events.md) separates processing failures, publication failures, schema skew and permanent refusals. |
| Configuration implied that failing readiness stops routing. | [Commerce](../../services/commerce/cmd/commerce/main.go) probes liveness for Compose. The [gateway](../../gateway/cmd/gateway/main.go) reports readiness independently. Corrected [configuration](../configuration.md#commerce-access_url-and-the-refund-reversal-runner). |
| The browser procedure omitted an evidence overwrite. | Linked the [preservation instructions](../runbooks/browser-forms.md). Historical measurements and reports remain intact. |
| The sprint and evidence indexes missed records. | Indexed [S-3 through S-12](../sprints/README.md) and the [scanner latency evidence](../evidence/README.md), including the inconclusive controls. |
| The Inventory recovery instructions said an unknown command would start the server. | Checked the [command registry](../../services/inventory/cmd/inventory/main.go) and [dispatcher](../../shared/go/cmdline/dispatch.go). The [runbook](../runbooks/domain-events.md#inventory-catalog-event-quarantine-operations) now states the exit status. |

## Changes from main

The incoming commits changed 55 Markdown files. Compared the changed paths with the guides,
read the new runtime, language and service-call decisions, and checked selected amended
sections against the affected code. Updated the [decision topics](../adr/README.md#read-by-change)
for ADR-073, ADR-089 and ADR-090. The earlier gap at ADR-073 has been filled.

- Preserved both [deployment warnings](../../README.md#quickstart) before the startup commands.
  Checked gateway deadlines, write retries, Payments broker independence and the credential
  choice on Commerce calls.
- Traced seated hold expiry, pending capacity cuts, provider keys, payment refusals and
  uncertain charge outcomes through the service guides. Checked the corresponding buyer
  messages, order actions, scanner camera and reconciliation paths.

## Scope and limits

- Before this patch, main contained 315 Markdown files (3,708,210 bytes) and 1,027 other
  files under `docs/` (31,224,790 bytes). Scanned Markdown for local references and checked
  decision numbers. Compared the decision, learning, runbook, evidence and sprint indexes
  with their directories.
- Read the project instructions, project and documentation READMEs, engineering rules,
  architecture, solution design, contract map, roadmap, known limits, development, testing,
  documentation maintenance and evaluation guidance. Inspected selected sections of product,
  workflow, configuration, convention, decision and recovery documents against source.
  Historical evidence was inventoried without replaying probes or validating every claim.
- Checked [build targets](../../Makefile), [CI jobs](../../.github/workflows/check.yaml),
  [code generation](../../scripts/generate-api.sh), Compose inputs, service routes, event
  subscriptions, web clients and test entry points. At the initial baseline, a fresh reader traced
  five tasks across the guides. That pass exposed missing links to Inventory tests and the Access resend guard.
- The required project instructions and documentation map went from 10,071 to 10,024 bytes
  (about 2,518 to 2,506 tokens at four bytes per token). The optional root README went
  from 3,262 to 3,194 bytes. Module guides load separately. The revised corpus contains
  327 Markdown files (3,745,619 bytes including this record).
- This was a source and navigation review. External URLs, live board state, deployed systems,
  browser journeys and a line-by-line audit of historical prose were outside the checks.
  The local link scan included Markdown headings and explicit HTML anchors. It excluded
  fenced samples and the ADR template. It does not reproduce every renderer rule.
  The [earlier two-model evaluation](results.md) applies only to its recorded candidate.
