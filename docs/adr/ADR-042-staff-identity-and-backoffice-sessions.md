# ADR-042: Staff identity lives in catalog; the back office holds the session

Date: 2026-08-03

## Status

Accepted

**Amended by TKT-197 (2026-08-03)** — the deputy now has a rule. See § *TKT-197 amendment*.

**Amended by TKT-191 (2026-08-03)** — *Decision 1 only*. Everything else stands.

**Amended by TKT-194 (2026-08-04)** — the back office is no longer catalog-only. See
§ *TKT-194 amendment* below.

**Amended by TKT-616 (2026-11-29)** — refund admission. One active refund per organizer and
order in this process, separate from the saved retry. See § *TKT-616 amendment* below.

**Amended by TKT-636 (2026-12-02)** — *TKT-616 amendment, item 8 only.* Item 8 states only the
settlement invariants. The exact-evidence rule applies to an unsettled request. An ordinary
decided refusal does not show whether a refund moved under its key. `resolveOrderForms` and its
tests own the per-case staff guidance.

**Amended on 2026-12-29** — *TKT-616 amendment, item 8.* Commerce's staff detail also settles a request when it names the exact key
as **completed**. Before, only an abandonment did. A refund that succeeded and whose answer was lost thus blocked the order for
24 hours, and another staff member could not replay it, because Commerce binds the key to the first one. A pending refund still
settles nothing. The page states Commerce's quantity, and it does not say that the tickets are void.

`POST /staff/authenticate` is **no longer public**: it is guarded like every other unsafe catalog
operation, by a dedicated `CatalogStaffWriteCredential`. The **conclusion** changed; the
**reasoning** did not. Decision 1's objection was to placing the *shared*
`INTERNAL_SERVICE_TOKEN` — one value opening commerce's refunds and inventory's operational holds —
inside a public-facing SSR process. A catalog-only credential removes that objection entirely, and
leaving one operation public would have meant an exception list inside a fail-closed scheme. The
earlier decision was not wrong; its constraint was lifted.

What this does **not** change: the anonymous login form is still the public deputy. Credential
guessing volume is now **bounded by a process-local limiter** (TKT-195, shipped — see § *TKT-195
amendment* below), not unbounded, and not eliminated. See § *TKT-191 amendment* below.

## Context

Until TKT-190 the back office had no authentication at all. `/admin/` was served to any caller who
could reach the gateway, and `web/backoffice/astro.config.mjs` justified disabling Astro's CSRF
guard with the words *"the gateway is the trust boundary for this internal, single-organizer staff
tool (no auth yet)"* — with a standing note to revisit *"if the back-office … gains per-user auth"*.
TKT-190 is that revisit.

Three things constrain where staff identity can go.

**ADR-002 cuts the system at five services plus a gateway**, and assigns *organizers/tenants* to
`catalog`. The gateway is the single public entry point and its route table is the security
boundary: `/api/<svc>/internal/` is registered to an edge-deny handler, so internal routes are
unreachable from outside by construction. The gateway owns no database and its `go.mod` has no
requires at all.

**`INTERNAL_SERVICE_TOKEN` is one shared value across every Go service** (`compose.yaml`, the
`&go-env` anchor). Whatever holds it can call `commerce`'s `/internal/orders/{id}/refunds`,
`inventory`'s `/internal/operational-holds` and `/internal/slots/{id}/capacity-adjustments`, and
`access`'s refund surface — not just the endpoint it was given the token for.

**Astro's `security.checkOrigin` cannot simply be switched back on.** The Node adapter builds its
request URL from the container's own `Host`, which behind the gateway is a service name, so the
comparison against the browser's `Origin` never matches — it 403s every POST. That is what TKT-105
found, and it would still be wrong behind TLS termination.

## Possible Solutions

- **Option 1 — a sixth `identity` service:**
    - Pros: the cleanest boundary, and the natural home if authentication ever grows (SSO, MFA,
      customer accounts sharing the machinery).
    - Cons: a direct ADR-002 deviation. Costs a new module, image, Compose service, migrate job,
      smoke override, `go.work` entry and gateway route before a single line of domain logic. Every
      caller becomes coupled to it, so it is the hardest option to walk back.
- **Option 2 — the gateway owns a staff store and enforces at the edge:**
    - Pros: one enforcement point, ahead of every service; nothing reaches an upstream unauthenticated.
    - Cons: gives a database, migrations, a KDF and session state to the one component deliberately
      built as a stateless route table with zero dependencies. Domain state at the edge is cheap to
      add and expensive to remove: undoing it later is a data migration, not a deletion.
- **Option 3 — catalog owns the accounts; the back office owns the session (chosen):**
    - Pros: no ADR-002 deviation — catalog already owns organizers and tenant-scoped configuration,
      and staff administer an organizer. One migration, endpoints in an existing contract, no new
      deploy unit. Enforcement sits in the app that actually serves `/admin/*`. The gateway stays
      stateless.
    - Cons: sessions are process-local (below). Enforcement is per-app rather than central, so the
      *next* staff-facing surface must opt in rather than inherit.

## Decision

**Staff accounts live in `catalog`** (`staff_accounts`, migration `0015`), and **the back office
owns the session** and enforces it in Astro middleware.

Four sub-decisions follow, each of which is the part most likely to be misread later:

**1. The authenticate operation is PUBLIC, not internal-token guarded.**
> ⚠️ **Superseded by TKT-191** — the operation is now guarded by a dedicated catalog-only
> credential. The reasoning below still holds and is why the *shared* token was refused; read it as
> the record of that argument, not as current behaviour. See § *TKT-191 amendment*.

`POST /staff/authenticate` is declared in catalog's public contract and requires no
`X-Internal-Token`. Its only credential is the staff password.

The tempting alternative — an `/internal/` endpoint the back office calls with the shared token —
buys nothing and costs a great deal. It buys nothing because the login *form* must be anonymous by
construction (a staff member cannot sign in through a page that requires a session), so an
unauthenticated caller already has a credential-submission channel that no session guards; making
the endpoint internal moves the front door without locking it. (Since TKT-195 that channel is rate
limited per identifier and per source, which bounds its volume without making it authenticated.) It costs a great deal because it would put the
shared internal credential inside a public-facing Node SSR process that renders operator input,
turning any SSRF or injection defect there into access to every service's internal surface.

Submission volume is a real problem, and the control for it is rate limiting — **TKT-195**, covering
the endpoint *and* the form. It is not addressed here.

**2. Sessions are in-process and are not persisted.** A back-office restart signs everyone out, and
a second replica would not share them. Both are true, and both are acceptable for a single-replica
Compose staff tool. The alternative costs a table, a migration and an expiry sweep to buy durability
nobody has asked for. When someone does, the session module is replaced without moving the
enforcement point — which is why this is the reversible choice, not merely the cheap one.

Expired entries are swept **on sign-in**, not only when their own token is presented again. Reading
is not enough on its own: the sessions that are never presented again — the tab someone closed — are
the common case, so expiry-on-read alone would let the map grow for the life of the process.

Sweeping is still not a bound, and the second review pass caught the claim that it was. Every
sign-in mints a new token while the old ones live out their full eight hours, so **one** valid
credential can inflate the map without limit — and the sweep is what degrades with it. The bound is
a **cap of five concurrent sessions per staff member**, oldest evicted: signing in on a sixth device
ends the first. The cap is per principal and never global, because a global one would let one busy
account evict a colleague's live session, turning a safety limit into a denial of service.

**3. CSRF is answered by two controls, and they do different things.**
- `SameSite=Lax` on the session cookie means the cookie is **not transmitted** on a cross-site POST,
  so a forged request arrives with no session. This depends on the browser honouring it.
- A **proxy-aware origin check** (`web/backoffice/src/lib/gate.ts`, run by the middleware on every
  unsafe method) compares `Origin` against the **public** origin the gateway reports through
  `X-Forwarded-Proto`/`X-Forwarded-Host`. Go's `httputil.ReverseProxy.SetXForwarded()` overwrites
  both from the real inbound request, so a client cannot forge them *through the gateway*. This does
  not depend on browser cooperation, and fails closed for callers that send no `Origin` at all.

Astro's own `checkOrigin` stays disabled, for the reason in Context. A synchronizer token was
rejected: it would add hidden fields and server state to every existing authoring form to defend
against the same thing, using an origin the trusted gateway already supplies.

The session cookie is scoped `Path=/admin`, **not** `Path=/`. The gateway serves the storefront at
`/`, the scanner at `/scanner/` and every service API at `/api/*` — all on the **same origin**. An
origin-wide cookie would therefore be attached by the browser to every storefront page view, every
scanner request and every API call, so any access log, error report or diagnostic echo in those
unrelated surfaces would capture a live, reusable back-office credential. `HttpOnly` does not help
here: it stops scripts reading the cookie, not servers receiving it.

**A password longer than 72 bytes is refused before the identifier is looked up**, and is never
handed to bcrypt. This is not input hygiene, it is the same timing property as above: bcrypt returns
`ErrPasswordTooLong` past 72 bytes *without doing the work*, and the KDF is the only thing masking
the cost difference between a row that was found and `sql.ErrNoRows`. The contract's `maxLength: 72`
cannot catch it — OpenAPI counts **characters**, bcrypt counts **bytes**, so 72 multibyte characters
validate cleanly at three times the limit. Both findings came from the TKT-190 adversarial review.

**4. Sign-in is by identifier alone, so `identifier_key` is unique across the whole table**, not per
organizer. Two organizers holding the same address would make the lookup ambiguous. v1 has a single
organizer; multi-organizer sign-in needs an organizer selector on the form and is out of scope.

### The adversary this constrains — and the ones it does not

Per ADR-021's rule, the claim is stated for the adversary it actually holds against.

**Closed:** an unauthenticated caller reaching the gateway can no longer read any `/admin/` page;
a captured session cookie stops working the moment its holder signs out or the eight-hour absolute
lifetime elapses; a cross-site page cannot drive a staff member's browser into a state-changing
back-office request; and an account enumerator learns nothing from either the response bytes or the
number of KDF comparisons, which are equal for an unknown identifier and a wrong password.

**Open, and deliberately so:**
- ~~**`/api/catalog/*` write endpoints remain unauthenticated.**~~ **Closed by TKT-191.** Every
  unsafe catalog operation now requires the staff-write credential; an unauthenticated caller
  reaching the gateway is refused. What replaces this gap is a narrower one, stated below: catalog
  authenticates the **deputy**, not the staff member.
- ~~**A credential holder could transition ANY organizer's resource by naming its id.**~~ **Closed by
  TKT-251** (TKT-199's subject). Authenticating the deputy is not the same as scoping the write:
  the path-id transitions — publish, archive, close, reopen and their series/season/festival
  siblings — took only a resource id, so the staff-write credential alone was authority over every
  tenant's resources. They now require the staff credential **and** the organizer assertion in one
  requirement object; the organizer is read from the verified assertion, never from the request; and
  the store predicate is `(id, organizer_id)`. A cross-tenant caller receives `ErrNotFound` — the
  refusal is **indistinguishable from "no such resource"**, because *why nothing happened* is itself
  a disclosure channel: a distinct error would confirm the resource exists in another tenant.
  Exposure while it was open was theoretical (`organizers` held one row), which is exactly why it was
  easy to leave open; ADR-002 requires the tenant id from day one so this is not retrofitted under
  pressure.
- **`COMMERCE_STAFF_WRITE_TOKEN` is not organizer-bound on its own — CLOSED for commerce by TKT-287.**
  As recorded by TKT-201: the token authenticates the **deputy** (the back-office process) and
  carries no tenancy, and every operation behind it took `organizer_id` from the request — the
  refund and void from the body, the order read from a query parameter — so a holder could name any
  organizer. Catalog had closed the same gap with the organizer assertion (TKT-245, ADR-058), but
  that assertion was an HMAC with a catalog-only key, so commerce could not verify it.

  **TKT-287 closed it** with the owner's decision to sign the assertion with **Ed25519** (ADR-058
  § Amendment): catalog alone holds the private key, and commerce verifies the same assertion with
  catalog's public key (`COMMERCE_ORGANIZER_ASSERTION_PUBLIC_KEYS`), which mints nothing. All three
  operations now require the staff credential **and** a valid assertion, inline, refusing with the
  same 404 as everything else (ADR-043, unchanged). The organizer comes from the verified assertion
  only: `organizer_id` is **deleted** from the refund and void bodies and from the read's query, not
  validated against the assertion. The shared `INTERNAL_SERVICE_TOKEN` no longer opens these three
  operations at all. The back office forwards the session's assertion on the refund.

  The asymmetry this bullet used to record is therefore gone: a holder of only a staff-write token
  can no longer choose an organizer at catalog **or** commerce. What stays open is ADR-058's list —
  a compromised back office replays the live assertions it holds; the private-key holder mints for
  any organizer; a writer with database access is untouched.
  Executed in `smoke/staff_tenancy_test.go`, `smoke/comped_order_void_test.go` and
  `smoke/staff_order_detail_test.go`, one case per predicate.
- **Anything already inside the Compose network** can address the back-office container directly and
  forge `X-Forwarded-*`, or address catalog directly and skip the gateway entirely.
- **Anyone holding `INTERNAL_SERVICE_TOKEN`** already has almost every service's internal surface;
  nothing here changes that. The exception since TKT-287: commerce's staff refund, void and order
  read no longer accept it at all — they require the staff credential **and** a verified organizer
  assertion.
- **Anyone who can write to catalog's database** can insert a staff account. State inside the
  database cannot constrain an adversary who writes to the database (ADR-021). This is
  authentication, not tamper-evidence, and no part of it is claimed to be.
- **Login attempt volume is bounded by a process-local limiter** (TKT-195), not by anything
  stronger. What that means precisely is in § *TKT-195 amendment*: one replica, in memory, empty
  after a restart.

## TKT-195 amendment — the limiter shipped, and what it does not do

`POST /staff/authenticate` is rate limited in catalog (`internal/api/ratelimit.go`) with two
budgets from `shared/go/ratelimit`:

- **per normalized identifier** — 10 per 15 minutes, which stops an account being ground at speed;
- **per source address** — 300 per 15 minutes, which stops one client walking a list at speed.

**"At speed" is doing real work in both lines.** These are token buckets that refill continuously,
not windows that lock and reset, so neither budget stops a patient attacker — it prices them. A
subject bucket admits one attempt every 90 seconds indefinitely; a source bucket admits one every
3 seconds. What the limiter buys is that credential stuffing has to run at a rate where it is
worth alerting on, not that it cannot run.

Both are spent **before the store lookup**, deliberately: a bucket that filled only for accounts
that exist would turn the 429 into the account oracle the shared 401 exists to prevent.

A source refusal does not spend a subject token. **That is a narrow property and it is worth
stating narrowly**: it means a client whose source budget is already exhausted cannot go on
draining a victim's subject budget with the requests it is being refused. It does **not** mean an
account cannot be locked out. The subject bucket is keyed on the normalized identifier **alone**,
not on identifier-and-source, so an attacker with a healthy source budget spends ten requests on
one identifier and that account is refused **from every source on that replica**. That is the
deliberate cost of a budget that protects an account from being ground: whoever spends it, the
account has spent it.

**How long that lasts, precisely.** The bucket refills continuously at `burst/window` — 10 tokens
per 900 seconds — and admits a request as soon as one token exists. So a victim whose bucket was
emptied is admitted again about **90 seconds** later, not after the full 15-minute window; that is
the same number the endpoint already advertises in `Retry-After`. Sustaining the denial therefore
costs the attacker one request every 90 seconds indefinitely, which is cheap but not free, and is
bounded by their own source budget of 300 per 15 minutes.

Two earlier drafts of this paragraph were wrong in opposite directions: the first claimed the
short-circuit prevented the lockout entirely, the second that it lasted a full window. Both were
refuted by review, the second by arithmetic the code already performs.

**State the limits rather than the reassurance.** This is an in-process, per-replica limiter:

- it bounds **one scripted client against one replica**, and a deployment with N replicas offers N
  times the budget;
- it is **in memory** and **empty after a restart or a deploy**;
- it does nothing against **distributed** abuse, an attacker **waiting out the window**, an
  **identifier walk** spread thin enough to stay under both budgets, or **source rotation**;
- the back office reaches catalog through the gateway, which replaces `X-Forwarded-For` with its
  own peer, so **every staff member signing in through the form shares one source key**. The
  source budget really bounds a caller scripting the gateway directly; the subject budget is what
  protects an individual account.

### Abuse telemetry, and the question it cannot answer

The limiter emits one record per decision — `allowed`, `throttled_source`, `throttled_subject` —
to the log, a counter and the request span, under `surface=staff_login`.

It carries **no subject identifier of any kind**, and that is a deliberate limit rather than an
omission. This surface is anonymous; its only candidate identifier is the attacker-chosen login
identifier, which must not be emitted, and a hash of it would still be one metric series per
attacker-chosen input while identifying nothing an operator could act on. Access's scanner
telemetry does carry a `subject_id` because there the subject is an authenticated device whose id
is the input to `access revoke-scanner`; there is no equivalent here.

So the telemetry answers **"is this surface under pressure, and which budget is firing"**. It does
not answer **"who"**, and a sustained rise is therefore an input to a deployment-level decision,
not to a targeted block.

One more thing the telemetry does not change, stated plainly because it is easy to read the
paragraph above as saying the opposite: **the request span carries the client IP.** `shared/go/obs`
wraps every handler in `otelhttp`, which sets `client.address` as an OTel HTTP semantic convention
on every request in every service. So "the telemetry emits no client IP" is true of the emitter and
false of the span it rides on. Changing that is a decision about `shared/go/obs` and every service's
tracing, not about this route.

**And the source key is only trustworthy behind the gateway.** `httpx.ClientIP` reads the last
`X-Forwarded-For` entry, and the gateway sets that header to its own peer (`SetXForwarded` with no
inbound copy), so a request arriving through the normal back-office path cannot choose its own
source key. A caller reaching catalog's port **directly** can forge the header and therefore mint a
fresh source bucket per request, which defeats the source budget entirely. The subject budget is
unaffected, and is what still bounds an attack on a named account. `shared/go/httpx/clientip.go`
documents the same limit at its source.

## Consequences

- **Positive:**
    - No new service, no new database, no new deploy unit; the gateway keeps its zero-dependency
      stateless-proxy property.
    - Every reversal is a deletion rather than a data migration: sessions are a module, accounts are
      one table in a service that already owns the tenant.
    - The back office stops using the hard-coded `DEFAULT_ORGANIZER_ID` and reads the organizer from
      the authenticated principal, which is the wiring the code comment had been waiting for.
- **Negative:**
    - Enforcement is per-app. A future staff-facing surface outside this Astro app inherits nothing
      and must gate itself — TKT-191's route matrix is where that stops being a per-app decision.
    - A back-office restart signs every staff member out, with no warning.
    - `role` is stored but interpreted nowhere. A reader of the schema will see a column that does
      nothing until TKT-191, and the migration says so.

## References

- TKT-190 (US-B1), TKT-22 (epic), TKT-191 (the role matrix), TKT-195 (login rate limiting)
- [ADR-002](./ADR-002-services-from-day-one.md) — the five-service cut; catalog owns organizers/tenants
- [ADR-004](./ADR-004-cache-first-read-path.md) — the "never" tier that auth responses take
- [ADR-006](./ADR-006-astro-storefront-shell.md) — the Astro SSR shell these pages live in
- [ADR-021](./ADR-021-ticket-lifecycle-trail-integrity.md) — name the adversary before claiming a guarantee
- [ADR-022](./ADR-022-out-of-band-service-migrations.md) — migration `0015` runs in the existing `catalog-migrate` job
- [browser-submit is the only checkOrigin catch](../learnings/2026-07-20-browser-submit-is-the-only-checkorigin-catch.md) — TKT-105


## TKT-191 amendment — catalog authenticates the deputy

Catalog requires `X-Catalog-Staff-Write-Token` on **every unsafe operation in its contract**. Public
reads opt out explicitly with `security: []`, so a newly added operation is closed by construction.

**The credential is catalog-only.** It is generated independently of `INTERNAL_SERVICE_TOKEN`, held
by catalog and the back office and nothing else, and deliberately absent from the shared `&go-env`
Compose anchor. A smoke test presents it to inventory's internal surface and asserts it does not
open, so the separation is tested rather than asserted.

**What this authenticates, precisely.** Catalog learns that a write came from **the back office**.
It learns nothing about *which staff member*, and enforces nothing about what that person may do.
The back office is therefore a **deputy** holding a credential that can perform every catalog
write, and today its rule is "any signed-in staff member". Per-role authorization is **TKT-197**.

Say it that way. "Catalog writes are authenticated" is true; "catalog enforces who may write what"
is not, and will not be until TKT-197.

**Consequences, honestly:**
- Compromise of the back-office SSR process now has **catalog-write** impact — it did not before,
  because it held no credential at all. It still has no access to any other service's internal
  surface, which is the trade the dedicated credential buys.
- Two secrets exist where one did. `make up` generates both, separately; one leaking does not imply
  the other.
- Catalog refuses to start without it (`runtimecfg.RequiredCredential`), following TKT-83: no
  working default ships in the repo.

**Adversaries closed:** an unauthenticated caller reaching the gateway can no longer create,
publish, archive or edit anything in catalog.

**Adversaries still open, unchanged by this ticket:** anyone inside the Compose network addressing
catalog directly; anyone holding either credential; anyone who can write to catalog's database
(ADR-021 — state inside the database cannot constrain an adversary who writes to it). This is
authentication, not tamper-evidence, and none of it is claimed to be.


## TKT-197 amendment — the deputy's rule is the role matrix

TKT-191's amendment said catalog authenticates the **deputy**, not the staff member, and that the
deputy's rule was *"any signed-in staff member"*. **That is no longer true.**

The principal now carries a **role** (`StaffRole`: `admin`, `box_office`, `finance`), and the back
office holds one declared **route→role matrix** (`web/backoffice/src/lib/authorization.ts`) read by
both the gate and the navigation. Two readers, one source — because the failure mode this closes is
a hidden link over a URL that still works, and that can only happen if the two disagree.

**Why the matrix lives here and not in catalog.** Since TKT-191 the browser holds no catalog
credential, so a staff member cannot reach a catalog write except through this app. That makes the
back office the only place a role can gate one. Putting role claims in catalog remains the rejected
option it was in TKT-191: it needs a signing key, a token format, and the vocabulary duplicated into
a second service.

**Fail-closed, at every layer that handles a role.** An unrecognised stored role does not
authenticate (catalog answers 500 — a data problem, not a credential one, so an operator is not sent
to reset a password that was never wrong). A response carrying an unknown role does not mint a
session. An unclassified route refuses. A role not on a route's list refuses. `provision-staff`
rejects a role outside the vocabulary at the point an operator can still fix the typo.

**The vocabulary has one home**: the `StaffRole` enum in catalog's contract, generating the Go
constants catalog validates against and the TypeScript union the matrix is typed on. Deliberately
**not** also a SQL `CHECK` — that would be a second hand-written vocabulary, and per ADR-021 it
constrains nobody who can write the database, who can equally drop the constraint or grant
themselves `admin`.

**Route selection follows Astro's own precedence — static, then dynamic, then rest.** Not
declaration order. A matcher that disagrees with the router about which route a URL *is* cannot be
trusted to say who may reach it: with first-match, adding a static finance-only
`/admin/venues/settlement` beside the admin-only `/admin/venues/[id]` would have handed the new page
the `[id]` rule, admitting admin and refusing finance — exactly inverted, and invisible to the
enumeration test because both templates exist in both sets.

**Anonymous access has one declaration.** The gate derives it from the matrix rather than from a
separate predicate. Two lists of what is public is one list too many, and the two had already
drifted apart on a bare `/admin/_astro` before anyone noticed.

**Role is snapshotted at sign-in.** There is no role-change surface today, so nothing can go stale.
When one is added it **must invalidate or refresh live sessions**; otherwise a demoted staff member
keeps their old role until sign-out, eviction, restart, or the eight-hour expiry.

**Adversary, precisely.** This constrains a **signed-in staff member driving a browser** — they
cannot reach a surface their role does not list, whether or not it was linked. It constrains nobody
holding `CATALOG_STAFF_WRITE_TOKEN`, nobody who controls the back-office process, and nobody who can
write catalog's database (who can simply set their own role). Authentication and authorization, not
tamper-evidence.

**What is not yet proven end to end.** "Box office cannot touch settlement" is half-proven: the
matrix can express and enforce a role-exclusive route, demonstrated on the catalog authoring surface.
The settlement surface itself does not exist — **TKT-23** owns it, and must add its page to this
matrix as `admin` + `finance` and drive the box-office refusal for real.


## TKT-194 amendment — the back office holds a second credential, and it moves money

This ADR said, repeatedly and on purpose, that the back office holds a **catalog-only** credential.
That is no longer true, and the sentence it replaces is worth keeping intact because the argument
behind it is the reason this amendment is narrow.

### What the original argument was, and why it still holds

TKT-191 withheld `INTERNAL_SERVICE_TOKEN` from the back office because **one value opens every
service's internal surface** — commerce's refunds and exchanges, inventory's operational holds,
access's ticket voids — and the back office is an internet-facing SSR process. A credential that
broad, held there, means one SSR compromise is a compromise of everything.

**That reasoning is unchanged and is exactly why the new credential is shaped the way it is.**
`COMMERCE_STAFF_WRITE_TOKEN` opens **one operation**: the staff refund. It does not open exchanges,
cancellation-refund runs, operational-hold conversion, group draw-down, or the buyer delivery-email
read — commerce's other seven internal operations still require the shared token, and a test
enumerates all seven to keep that true rather than trusting the sentence.

### What changed

| | before TKT-194 | after |
|---|---|---|
| catalog writes | `CATALOG_STAFF_WRITE_TOKEN` | unchanged |
| commerce staff refund | **unreachable** | `COMMERCE_STAFF_WRITE_TOKEN`, that operation only |
| every other internal route | `INTERNAL_SERVICE_TOKEN`, not held here | unchanged |

**The honest cost, stated plainly:** an internet-facing process now holds a credential that moves
money. Before this ticket, an SSR compromise could author catalog content; now it can also refund
completed orders, up to 50 tickets per request, without limit on the number of requests. There is no
approval step, no per-refund or cumulative value cap, and no review surface. Those are not
oversights this amendment closes — they are the controls a production deployment would add, and
naming them here is how the next person knows they are missing.

### Why the credential and not a gateway route

The refund lives under `/internal/`, which the gateway edge-denies by construction — ADR-002 makes
the route table *the* security boundary. Reaching it could have been done by adding a named exception
to that table. It was not, because **the exception would have published a money-moving endpoint to
the public internet** behind a single bearer token, while granting the back office nothing: it is a
server-side process on the container network and can already open a socket to `commerce:8080`.

So it reaches commerce **directly**, exactly as access already reaches commerce's delivery-email read
(`COMMERCE_URL: http://commerce:8080`). The gateway's `/internal/` deny remains **absolute, with no
exceptions**, and a smoke test asserts the refund path is still edge-denied — an assertion that
matters more after this ticket than before it.

### The deputy boundary, restated

Commerce authenticates **the deputy**, not the staff member: it knows the request came from the back
office, not who is sitting at it. Which staff member may refund is decided **here**, by the route
matrix — `/admin/orders` is `admin` + `box_office` (owner decision, 2026-08-04: box office refunds,
because an admin-only refund in a system with no delegation means the admin password gets shared,
which destroys attribution rather than protecting it).

`actor` therefore carries the weight. It is the signed-in staff member's id, taken from the session
and never from the form, and it is what makes a refund attributable at all.

### An unresolved refund is server state, and the residual is named

A refund whose response is lost may have moved money. The only safe next step is
replaying the **same** idempotency key, so the console must keep offering that key
— across a fresh lookup, a reload, and a shift change to another operator, because
commerce deliberately leaves the order `completed` with quantity still refundable.
An operator offered a freshly keyed refund form in that state is one click from
refunding a customer twice.

Neither request state nor a hidden form field can carry that. Request state dies
with the request, and a browser-supplied field is not evidence of provenance —
a forged or stale value could name a key other than the one that actually became
ambiguous, discarding the only replay-safe key there was. So the back office
holds it **server-side, keyed by organizer and order**, and the ordinary refund
form is suppressed while anything is outstanding.

**What that does not cover, stated plainly:** the store is in-memory, beside the
session store, so it does not survive a process restart and is not shared between
replicas. The back office runs as one container today; a second would need this in
Postgres or Redis. A restart *during* an outage still loses the key, and the
reconciliation is then manual.

**The durable answer is a read, not a store.** Commerce already knows what happened
to that key — the ambiguity is only about whether the back office learned it. A
read of an order's refunds would settle it definitively and make this store an
optimisation rather than a control. There is no such read (`OrderState` is
`{order_id, status}`), which is **TKT-201**'s territory.

### Name the adversary (ADR-021)

`actor` is **honest-operator attribution**. It records which signed-in staff member drove a refund,
and it is evidence in a dispute about who did what.

It is **not** evidence against an adversary who can write to commerce's database, forge a session, or
reach commerce's port with the credential — any of those can produce a refund row naming anyone. The
claim this supports is "we can tell which operator refunded this", not "this refund is tamper-evident".

### References

TKT-194 (US-B5), TKT-191, TKT-197, TKT-193, ADR-002 (the route table is the boundary),
ADR-037 (a refunded order stays completed), ADR-040 (idempotency), ADR-001 (money), ADR-021 (name the
adversary). **TKT-203** carries the resend, which does not exist. Refund limits, approval and a review
surface are unowned.

## TKT-616 amendment — one active refund per order, separate from the saved retry

### Context

The saved retry (§ *An unresolved refund is server state*) records a refund after its answer. It
does not control a refund that is still in flight. Two forms rendered before either answer can
carry two keys, and each key could reach Commerce. Commerce makes a repeat of one key safe. It does
not make two keys for one order safe. The saved retry also has a 24-hour TTL and a 1,000-entry bound,
so it can expire or be evicted while its replay is in flight.

### Decision

1. **Exclusive local admission.** While one request sends a refund, it holds the *active claim*
   for its organizer and order. Organizer and order UUIDs compare without case. The claim is
   separate from the saved retry: the expiry, eviction or retirement of the retry does not release
   it. Only the handle that acquired the claim releases it.
2. **Admission order.** The refund handler checks the claim, then the saved retry, then acquires
   the claim. It decides in one synchronous turn, before any `await`.
3. **Same key: join.** A submission with the held key sends no write. It waits for the owner's
   shared completion and shows the owner's result, terms and HTTP status. The completion always
   resolves. When the owner's dispatch throws, the owner request still fails, and a waiter shows one
   safe alert that names the owner's terms and no exception detail.
4. **Different key: refuse.** A submission with another key is refused before it reaches Commerce.
   The page names the blocking request by key, quantity and reason, says that this response cannot
   report its outcome, and asks staff to look up the order again before another refund. That
   response offers no fresh refund form, also when the claim ends during its lookup. It asks staff
   to wait first only while the same claim instance is still held. A later claim with the same key
   is a different claim.
5. **Visible while held.** Every other response that finds a held claim shows that a refund is in
   progress and offers no fresh refund form. The status names the claim held at the page's final
   read, also on a joined response. A saved retry form stays available, and the instruction to wait
   replaces the instruction to use it.
6. **Publication before release.** The owner saves or settles the retry, then releases the claim,
   then resolves the completion, in one turn. An ambiguous answer saves the request with a new
   24-hour window at the newest eviction position. A decided refusal of a saved retry keeps a live
   entry's timestamp and terms. If the entry expired or was evicted during the call, the owner saves
   it again with a new window. When Commerce's scoped staff detail confirms the exact active key as
   abandoned during the call, the claim records it and the owner does not restore the retry.
7. **Lifetime.** The claim lasts for the local dispatch and its synchronous outcome handling. The
   upstream call and its body read use the five-second `withUpstreamDeadline`. The claim has no TTL
   of its own.
8. **Exact evidence before a fresh form for an unsettled request.** A request is its key, quantity
   and reason. An ambiguous answer leaves its request unsettled. Only a success, a coded
   abandonment, or Commerce's scoped staff detail naming the exact key as abandoned or completed settles an
   unsettled request. The expiry or eviction of the saved retry does not. These invariants apply:
   - An ordinary decided refusal of a saved retry settles that retry attempt. The original request
     stays unsettled.
   - A coded abandonment settles its exact key, and a fresh form after it has blank terms. The
     staff detail can also confirm the exact key as abandoned or completed and settle a saved request, including
     during the call (item 6).
   - An ordinary decided refusal of a dispatch that had no saved retry at admission leaves no
     unsettled request for that action. The page can then show a correction form with the
     submitted terms when its other conditions permit it. A refusal does not show whether a refund
     moved under the key. The saved retry can expire before the dispatch, and Commerce can refuse
     a fingerprint mismatch against an existing refund under the same key.
   - While this page's action, including a joined result, or the saved request that blocked it
     names a request that no evidence above settled, the page shows no fresh correction form. The
     expiry or eviction of the saved retry does not change this.
   - While a saved request that the page found before its staff detail read stays unsettled, and
     the retry form does not carry its exact key and terms, the page shows no fresh correction
     form and tells staff to reconcile that request.

   `resolveOrderForms` in `web/backoffice/src/lib/order-actions.ts` is the source of the per-case
   staff guidance. Its tests in `web/backoffice/test/order-actions.test.ts` and
   `web/backoffice/test/mutation-pages.test.ts` pin that guidance.

A Commerce read of an order's refunds (TKT-201) can replace the saved retry storage. It cannot
replace the claim, because a read cannot see a request that is still in flight.

### Limits and residuals

- **Process-local.** A restart loses every claim and saved retry. Each replica holds its own
  claims, so two replicas can each admit one key for the same order.
- **Local deadline.** A request that this process timed out can still run at Commerce after the
  claim ends.
- **Joined identity.** A joined submission inherits the owner's staff identity at Commerce. Commerce
  fingerprints the key over the actor (`refundFingerprint`, `services/commerce/internal/store/refunds.go`).
  When staff A joins staff B's replay of A's saved retry, B's actor goes on the wire, and A can see
  a generic 409. A must then retry the saved form.
- **No outcome after a refusal.** After a different-key refusal, the console has no read that shows
  the outcome of the blocking request. A later lookup can show a blank fresh form after that request
  succeeded. Staff reconcile from Commerce's records. This is an accepted residual of the owner's
  decision to join same-key submissions and refuse other keys.

### References

TKT-616, TKT-194, TKT-201 (the refund read), TKT-525 and ADR-087 (abandonment), ADR-088 (redirects).
