// The event builder without its HTML (TKT-192, TKT-200, TKT-368).
//
// One request in, and either a redirect or everything that the page renders out. The page
// decides nothing. Its header says why the form and the writes have this shape.
import { AmbiguousMutationError } from './upstream';
import {
  CatalogApiError,
  createEvent,
  createPerformance,
  createTicketType,
  getVenues,
  publishPerformance,
} from './catalog';
import {
  catalogRefusalKey,
  parseCurrency,
  parseLocalizedName,
  parseMinorUnits,
  type ParseError,
} from './event-builder';
import { UI_STRINGS, fill, splitAt, type UiLanguage } from './ui-strings';
import type { StaffPrincipal } from './session';

/**
 * What the alert says. `detail` is catalog's own reason, kept verbatim after a lead in the UI
 * language and rendered under lang="en", because it is catalog's English and the part that says WHY.
 */
export type PageError = { message: string; detail?: string };

export async function eventPage(
  request: Request,
  staff: StaffPrincipal,
  here: string,
  lang: UiLanguage,
) {
  const url = new URL(request.url);
  const t = UI_STRINGS[lang];

  const parseError = (e: ParseError): PageError => ({ message: fill(t[e.key], e.params) });
  const refusal = (e: CatalogApiError): PageError => ({ message: t[catalogRefusalKey(e.status)], detail: e.message });

  /** Catalog's slot status, said in the UI language. Display only. */
  const statusLabel = (status: string | null | undefined): string => {
    switch (status) {
      case 'draft':
        return t.statusDraft;
      case 'published':
        return t.statusPublished;
      case 'archived':
        return t.statusArchived;
      case null:
      case undefined:
        return t.statusUnknown;
      default:
        // A status this page does not know is shown as catalog spelled it, rather
        // than hidden behind "unknown".
        return status;
    }
  };

  // Progress, carried across requests. Present ids mean that step succeeded.
  let eventId = url.searchParams.get('event');
  let performanceId = url.searchParams.get('performance');
  let ticketTypeId = url.searchParams.get('ticket_type');

  // On a failed submit we re-render rather than redirect, so the operator keeps
  // what they typed (COS-4). `errorField` drives which input is flagged.
  let error: PageError | null = null;
  let errorField: string | null = null;
  let submitted: Record<string, string> = {};
  let venues: Awaited<ReturnType<typeof getVenues>> = [];
  // Set ONLY by a publish this request performed, from catalog's own response.
  // Never from the URL: an earlier version took it from a `published=1` query
  // parameter any admin could type (ai-review pass 1). Nor from a public-list
  // lookup: that proved "published and priced", which is not the same as sellable,
  // and searched every organizer's events (pass 2). The honest claim is the one
  // catalog just made to us, about the slot we just published.
  let publishedStatus: string | null = null;

  // The read is inside the error path: a catalog failure must render this page's
  // readable message, not abort SSR into a 500 that says nothing (pass 1).
  let readFailed = false;
  try {
    venues = await getVenues(staff.organizerId);
  } catch (e) {
    readFailed = true;
    error = e instanceof CatalogApiError ? refusal(e) : { message: t.catalogUnavailable };
  }

  // TKT-200: one idempotency key per rendered create form.
  //
  // The key must originate with the state the operator acted on — the page they
  // were looking at — and travel back unchanged, which is what makes a
  // double-click two requests carrying ONE key. Minting it inside the client, or
  // per fetch, would give the retry a fresh key and create the second row this
  // ticket exists to prevent: the mechanism would be present, wired, and inert.
  //
  // `crypto.randomUUID` is available in the SSR runtime (Node 20+ / workerd) and
  // in every browser this back office supports; nothing here runs in the browser
  // regardless — the value is rendered into a hidden input server-side.
  const freshKey = (): string => crypto.randomUUID();

  // Keys for the forms this request renders. When a POST re-renders the form it
  // received, that form's key is REPLACED below by the submitted one (see
  // `carriedKey`).
  let eventKey = freshKey();
  let performanceKey = freshKey();
  let ticketTypeKey = freshKey();

  if (request.method === 'POST') {
    const form = await request.formData();
    const action = String(form.get('_action') ?? '');
    const field = (name: string) => String(form.get(name) ?? '');
    submitted = Object.fromEntries([...form.entries()].map(([k, v]) => [k, String(v)]));

    // The SUBMITTED key, not a fresh one, whenever this request re-renders the
    // form it received.
    //
    // The case that needs it is the AMBIGUOUS write: when catalog's answer is lost
    // (a reset connection, a 5xx, an unreadable success — AmbiguousMutationError),
    // catalog may already have created the row under that key. Re-rendering the
    // same key makes the operator's retry the SAME request, so catalog answers
    // with the row it may have created instead of creating a second one. A fresh
    // key there would make the retry a new write and could duplicate the row.
    //
    // After a definite refusal (a local validation failure, or a catalog 4xx) THIS
    // submit created no row — catalog stores the key on the row it creates
    // (migration 0020) — so carrying the key adds nothing and costs nothing. If an
    // earlier ambiguous write did commit under it, a resubmit with different terms
    // gets catalog's 409 "idempotency key reused with different terms", which is
    // the reconcile-first answer the ambiguous message asks for.
    //
    // Double-click protection does not depend on any of this: two clicks on ONE
    // rendered form both send that form's hidden key, whichever key was rendered.
    //
    // A fresh key is minted when the submitted value is EMPTY or the field is
    // absent: `||` treats the two alike.
    const carriedKey = (name: string) => field(name) || freshKey();
    if (action === 'create-event') eventKey = carriedKey('idempotency_key');
    if (action === 'create-performance') performanceKey = carriedKey('idempotency_key');
    if (action === 'create-ticket-type') ticketTypeKey = carriedKey('idempotency_key');

    try {
      // There is still deliberately NO page-side replay guard here, and since
      // TKT-200 there is no longer anything for one to do.
      //
      // History, because the shape recurs: an earlier version refused a step whose
      // id was already in the query string. It could never fire (TKT-192 ai-review
      // pass 2) — a resubmitted POST carries the ORIGINAL url, which by
      // construction lacks the id that POST produced — so every legitimate create
      // ran again and every duplicate got through. It was removed rather than
      // repaired: a guard that reads as protection and provides none is worse than
      // none.
      //
      // What closes the race now is the SERVER: each create form carries a hidden
      // idempotency key, catalog scopes it by organizer under a unique index, and
      // two submits of one key produce one row and two identical responses. That
      // is a guarantee no page-side logic could offer, because both requests are
      // in flight before either id exists.
      //
      // So this page's remaining job is only to keep the key STABLE — mint one per
      // rendered form, re-render the submitted one after a refusal — which is what
      // the `carriedKey` block above does. Post/redirect/get still removes the
      // accidental refresh; it was never what made the guarantee.
      if (action === 'create-event') {
        const name = parseLocalizedName({ en: field('name_en'), fr: field('name_fr') });
        if (!name.ok) {
          error = parseError(name.error);
          errorField = `name_${name.field}`;
        } else {
          const created = await createEvent(
            staff.organizerAssertion,
            staff.organizerId,
            name.value,
            eventKey,
          );
          return { redirect: `${here}?event=${encodeURIComponent(created.id)}` };
        }
      } else if (action === 'create-performance') {
        // Only THIS step needs the venue list, so only this step is blocked when
        // that read failed (pass 3 — gating every write also stopped writes whose
        // endpoints were healthy).
        //
        // Not by throwing: a plain Error lands in the catch below, which only
        // recognises CatalogApiError, and would replace the real venue-read reason
        // with the generic fallback (pass 4). The error is already set; leave it.
        if (readFailed) {
          // error already describes the venue read failure
        } else {
          const perf = await createPerformance(staff.organizerAssertion, staff.organizerId, {
            eventId: String(eventId),
            venueId: field('venue_id'),
            startsAt: field('starts_at'),
            timezone: field('timezone'),
          }, performanceKey);
          return { redirect: `${here}?event=${encodeURIComponent(String(eventId))}&performance=${encodeURIComponent(perf.id)}` };
        }
      } else if (action === 'create-ticket-type') {
        const name = parseLocalizedName({ en: field('tt_name_en'), fr: field('tt_name_fr') });
        const amount = parseMinorUnits(field('amount'));
        const currency = parseCurrency(field('currency'));
        const bad = [name, amount, currency].find((r) => !r.ok);
        if (bad && !bad.ok) {
          error = parseError(bad.error);
          errorField = bad.field === 'en' || bad.field === 'fr' ? `tt_name_${bad.field}` : bad.field;
        } else if (name.ok && amount.ok && currency.ok) {
          const tt = await createTicketType(staff.organizerAssertion, staff.organizerId, {
            performanceId: String(performanceId),
            name: name.value,
            amount: amount.value,
            currency: currency.value,
          }, ticketTypeKey);
          return { redirect: `${here}?event=${encodeURIComponent(String(eventId))}` +
              `&performance=${encodeURIComponent(String(performanceId))}` +
              `&ticket_type=${encodeURIComponent(tt.id)}` };
        }
      } else if (action === 'publish-performance') {
        // No redirect on the terminal step: the confirmation renders from
        // catalog's OWN response, so the page can only claim what catalog just
        // told it. Publishing is idempotent server-side (ADR-018), so a refresh
        // that re-posts is harmless — which is what makes forgoing PRG safe here,
        // and nowhere else on this page.
        const slot = await publishPerformance(
          String(performanceId),
          staff.organizerAssertion,
          staff.organizerId,
        );
        // `published`, not merely truthy. Catalog's publish updates and rereads in
        // separate statements, so a concurrent archive can return `archived` here
        // — and rendering that under "Publication accepted" would report a slot
        // that is not on sale as though it were (ai-review pass 3).
        if (slot.status === 'published') {
          publishedStatus = slot.status;
          // Supersede an earlier venue-read failure: it is about a list this step
          // never needed, and rendering it beside "Publication accepted" would
          // show an error and a success for the same request (pass 4).
          error = null;
        } else {
          error = { message: fill(t.publicationNotPublished, { status: statusLabel(slot.status) }) };
        }
      }
    } catch (e) {
      // Catalog's own message, verbatim — it is the one that says WHY, and the
      // refusals that matter here are catalog's to make (ADR-018): a grouped
      // festival day publishes through its festival, an archived slot cannot
      // transition, a slot with no ticket type is not sellable. Surfacing our own
      // paraphrase would be a second lifecycle opinion. TKT-368 adds only a lead in
      // the UI language before it, chosen by status class (D1(d)).
      error = e instanceof CatalogApiError
        ? refusal(e)
        : e instanceof AmbiguousMutationError
          ? { message: action === 'publish-performance' ? t.publishAmbiguous : t.saveAmbiguous }
          : { message: t.catalogUnavailable };
    }
  }

  const step = publishedStatus ? 5 : ticketTypeId ? 4 : performanceId ? 3 : eventId ? 2 : 1;
  const val = (name: string) => submitted[name] ?? '';
  const [reportedBefore, reportedAfter] = splitAt(t.publicationReported, 'status');

  return {
    redirect: null,
    statusLabel, error, errorField, venues, publishedStatus, readFailed, eventKey, performanceKey,
    ticketTypeKey, step, val, reportedBefore, reportedAfter,
  };
}
