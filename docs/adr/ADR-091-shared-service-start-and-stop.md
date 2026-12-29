# ADR-091: One shared package starts and stops the Go services

Date: 2026-12-29

## Status

Accepted

## Context

The five services and the gateway each had their own copy of the same code: the error output of a command, the migration
job, the health probe, the port, the telemetry, the health checks, the HTTP server and the stop. The copies were 40 to 200
lines in each `main.go`.

The stop had three versions. Access drained every consumer result, Inventory read one, and Catalog, Commerce, Payments and
the gateway had no consumer. The same defect was corrected twice (TKT-98 in Access, TKT-121 in Inventory): half of the
clean stops exited non-zero.

## Possible Solutions

- **Option 1: a package of small functions, one for each step.**
    - Pros:
        - A correction reaches each binary.
        - Each service keeps its own `run`, so the order of its credentials and dependencies stays visible.
    - Cons:
        - `run` still repeats the calls.
- **Option 2: a framework that calls the service.**
    - Pros:
        - Less code in each `main.go`.
    - Cons:
        - The credential checks and the start order differ in each service. Hooks for them would hide what matters.
- **Option 3: keep the copies.**
    - Cons:
        - The copies had already become different.

## Decision

**We adopt Option 1**, in `shared/go/service`.

- It has `Exit`, `Migrate`, `Healthcheck`, `Addr`, `ConfigFromEnv`, `SignalContext`, `Telemetry`, `DBCheck`, `NATSCheck`,
  `NewServer`, `Consumers` and `Serve`.
- `Serve` takes the results of zero or more consumers. It uses the rule of Access for all: every result that has arrived
  can decide the exit status, and a cancellation that the stop caused cannot. The snapshot of
  [ADR-034](./ADR-034-shared-durable-consumer-lifecycle.md) stays.
- A service checks its credentials before `Telemetry` and before its first connection, as before. The package does not read
  credentials.
- The package does not import a database driver or NATS. The service gives the driver and the `IsConnected` method.
- The stop of the workers of Commerce and of the relay of Catalog stays in those services, because their order is theirs.

## Consequences

- **Positive:**
    - One stop, with one set of tests, for six binaries.
    - A new service needs no copy.
- **Negative:**
    - A defect in the package reaches all six binaries at once.
- **Small changes of behaviour:**
    - An error of a Payments command now starts with `payments <command>:`, as in the other services. The gateway also
      names the command now.
    - Access checks the minimum of `HTTP_WRITE_TIMEOUT` after it read the database limits. With two invalid settings, it
      can name the other one first.
    - A consumer that ends without an error now also stops the server cleanly. No consumer does that today.
- **Revisit when:** a service needs another way to stop. Then change `Serve`, and do not copy it.

## References

- [ADR-022](./ADR-022-out-of-band-service-migrations.md) (the migration job) ·
  [ADR-034](./ADR-034-shared-durable-consumer-lifecycle.md) (the consumer lifecycle)
- TKT-98, TKT-121 and TKT-122 (the stop)
