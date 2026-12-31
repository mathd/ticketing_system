# ADR-094: Go test selection for the gate

Date: 2026-12-31

## Status

Accepted

## Context

The static stage ran all ordinary tests. The service and end-to-end stages ran 3,584
of those tests and subtests a second time because the Go smoke tag adds files to a
package. Test name lists have missed new tests in the past.

## Decision

Use Go's package and file selection to assign whole packages to the stages of
[ADR-086](ADR-086-parallel-ci-gate-parts.md). Run a mixed package once in its smoke
stage if that build includes every ordinary test file. Keep the ordinary run too
if a build constraint excludes an ordinary test file from smoke.

This keeps package setup, subtests and coverage checks together. Filtering individual
test names would require special handling for package coverage and for new tests.

## Consequences

A local gate reports a failure in a mixed package after the stack starts. Standalone
`make test-go` still runs ordinary tests from all packages without a stack. A new
service with smoke tests needs a stage that supplies its database configuration.

## Scheduling the selected packages

[ADR-095](ADR-095-parallel-local-gate.md) supersedes this initial schedule.

Keep the single application stack and the unfiltered local end-to-end run from
[ADR-086](ADR-086-parallel-ci-gate-parts.md). Start two database workers after
Compose reports ready. Inventory runs on one PostgreSQL server. Access and Catalog
share a second in sequence. Each worker uses the stack's pinned image and a private
temporary data directory. Separate servers keep cluster-wide lock counts and the
on-sale statement statistics independent. The extra servers cost memory while the
gate runs.

Commerce calls the live Payments service. Keep both suites and their journal
checks ahead of end-to-end traffic. Wait for both database workers and propagate
their failures even when the foreground tests pass. Keep the recovery server for
Access separate from all three accepting servers.
