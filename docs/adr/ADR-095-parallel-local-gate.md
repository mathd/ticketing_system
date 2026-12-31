# ADR-095: Run independent gate checks on isolated stacks

Date: 2026-12-31

## Status

Accepted. Amends [ADR-086](ADR-086-parallel-ci-gate-parts.md),
[ADR-092](ADR-092-shared-test-schemas.md) and [ADR-094](ADR-094-go-test-selection.md).

## Decision

Hold the existing gate lock through teardown. Finish dependency installation and
contract generation before starting concurrent readers. Compile native and Linux
binaries into different directories. Start smoke only when its inputs are complete.
A failure in any branch fails the gate.

Run the two complementary end-to-end groups from CI on separate local stacks.
Give each its own project, ports, credentials and storage. Check the live journal
and lifecycle trail on both. Keep the corruption cases and pin reconciliation on
the regular stack, which has the required seat maps. Run the service suites in
a third project with their own Payments service and PostgreSQL servers. Verify
the journal of that Payments service after the Commerce calls.

PostgreSQL migrations now account for much of the service tests. Use the template
option from ADR-092 for fixtures that need the current schema on disposable
servers. Migrate an empty template once per service and prevent connections to it.
Each fixture gets a new database copy. Close all its pools and drop the copy with
a deadline. Keep schema creation for tests that need a custom starting state,
migration history or fault controls. Retain the schema path for standalone runs.

## Consequences

The local gate uses more memory and Docker resources. The isolated stacks allow
the alert and load windows to run without traffic from other tests. As in CI, the
regular group alone must cover all required operations. A filtered group must
report every named slow test. The hermetic run still exercises one complete stack.
