// The channel-allocation editor of one slot without its HTML (TKT-244, TKT-250, TKT-286).
//
// One request in, and either a redirect or everything that the page renders out. The page
// decides nothing. Its header says why the form and the writes have this shape.
import {
  type AllocationFormErrors,
  type AllocationRow,
  allocationRowsFromAvailability,
  allocationErrors,
  parseAllocationForm,
  parseAllocationRevision,
  toAllocationRequest,
  MissingAllocationChannel,
  UnknownAllocationChannel,
  UnzonedReleaseTime,
  BlankedReleaseTime,
} from './allocation-form';
import { type Channel, listChannelsForOperator } from './catalog';
import {
  type ChannelAvailability,
  InventoryApiError,
  type StaffAvailability,
  getStaffAvailability,
  replaceChannelAllocations,
} from './inventory';
import { AmbiguousMutationError } from './upstream';
import type { StaffPrincipal } from './session';

/** The one operation that a submitted `_action` may name. */
export const CLEAR_ALLOCATIONS = 'clear-allocations';

export async function slotPage(
  request: Request,
  staff: StaffPrincipal,
  slotId: string,
  here: string,
) {
  let status = 200;
  let errors: AllocationFormErrors = { rows: {} };
  // Release-time refusals render beside the RELEASE input, not the cap input which
  // `errors.rows` drives — putting a message about a timestamp under a number field
  // is how an operator ends up editing the wrong thing (TKT-302 ai-review [high]).
  let releaseErrors: Record<string, string> = {};
  // The rows as submitted, so a refusal re-renders what the operator typed rather than
  // discarding it back to the stored values.
  let submitted: AllocationRow[] | null = null;
  // The revision the submission carried, kept so a refusal re-renders THAT value rather
  // than the current one (TKT-250). Re-rendering the fresh revision after a stale-write
  // refusal would make the operator's second click succeed silently — the same lost update
  // the refusal just prevented, one click later.
  let submittedRevision: number | undefined;

  // The read sits in its own error path: a service failure must render this page's readable
  // message, not abort SSR into a 500 that says nothing.
  //
  // It runs BEFORE the write, because the write needs it (ai-review pass 2). A save must
  // preserve the boundaries the operator did not touch, and the only trustworthy source for
  // those is inventory itself — NOT a hidden input. Hidden fields are client-controlled and
  // can be stale or forged, so treating them as evidence of stored state would let a crafted
  // POST write an `opens_at`/`closes_at` this screen does not even expose for editing.
  let availability: StaffAvailability | null = null;
  try {
    availability = await getStaffAvailability(slotId, staff.organizerId);
  } catch {
    // The null value drives both the POST refusal and the rendered outage message.
  }
  const readFailed = availability === null;

  const isPost = request.method === 'POST';
  const postedForm = isPost ? await request.formData() : null;
  const operations = postedForm ? postedForm.getAll('_action') : [];

  if (isPost && postedForm && operations.length > 0 && !(operations.length === 1 && operations[0] === CLEAR_ALLOCATIONS)) {
    // An operation this page does not offer, or the same selector repeated. Refused before
    // anything is read as an instruction, and nothing is written.
    status = 400;
    errors = { rows: {}, form: 'This request names an operation this page does not offer. Nothing was changed.' };
  } else if (isPost && postedForm && operations.length === 1) {
    // CLEAR ALLOCATIONS (TKT-286). Builds the empty set ITSELF and ignores every other
    // submitted field — there is no row, organizer or intent flag to forge. It writes only
    // when the POST's OWN fresh read (above) succeeded, says the pool is seated, and shows at
    // least one allocation row. The rendered page cannot constrain a crafted POST, and
    // inventory itself accepts an empty replace on a GA pool (and burns a revision on an
    // empty seated one), so this page is the only guard.
    //
    // The revision sent is ALWAYS the submitted one. The fresh read's would be compared
    // with itself and match every time — a precondition that cannot fail.
    //
    // Honest-writer boundary, not tamper-evidence (ADR-021): the read and the PUT are
    // separate requests, and a pool's kind is immutable only because provisioning never
    // changes it, not because the schema forbids it. A writer with database access could
    // change it between the two.
    submittedRevision = parseAllocationRevision(postedForm);
    const refuseClear = (message: string) => {
      status = 400;
      errors = { rows: {}, form: message };
    };
    if (availability === null) {
      refuseClear('Inventory could not be read, so nothing was cleared. Try again.');
    } else if (availability.inventory_kind !== 'seated') {
      refuseClear('Clearing allocations is only offered for a seated slot. Nothing was changed.');
    } else if (availability.channels.length === 0) {
      refuseClear('This slot has no allocations to clear. Nothing was changed.');
    } else if (submittedRevision === undefined) {
      refuseClear('This form was submitted without its revision, so nothing was cleared. Reload the page and try again.');
    } else {
      try {
        await replaceChannelAllocations(slotId, {
          organizer_id: staff.organizerId,
          allocation_revision: submittedRevision,
          allocations: [],
        });
        return { redirect: here };
      } catch (e) {
        if (e instanceof InventoryApiError) {
          errors = e.code === 'allocation_revision_mismatch'
            ? { rows: {}, form: 'Someone else changed this slot’s allocations, so nothing was cleared. Reload the page before clearing them.' }
            : allocationErrors({ error: e.message, code: e.code, channel: e.channel }, []);
        } else if (e instanceof AmbiguousMutationError) {
          errors = {
            rows: {},
            form: 'Inventory may have saved this allocation set, but its response could not be verified. Reload and reconcile the current allocations before retrying.',
          };
        } else {
          errors = { rows: {}, form: 'Inventory could not be reached. Nothing was cleared — try again.' };
        }
      }
    }
  } else if (isPost && postedForm && availability?.inventory_kind === 'seated') {
    status = 400;
    errors = {
      rows: {},
      form: 'This slot uses reserved seating. Use the Clear allocations action to remove stored allocations.',
    };
  } else if (isPost && postedForm) {
    // The GA editor save path is unchanged. The seated no-action POST refusal runs above.
    const form = postedForm;
    const rows = parseAllocationForm(form);
    submitted = rows;
    // The revision the RENDERED PAGE carried — not the one the fresh read above just
    // returned (TKT-250). Sending the fresh one would compare inventory's current value
    // against itself and match every time; the precondition would be structurally
    // incapable of failing, which is worse than not having it, because the editor would
    // report protection it does not have.
    submittedRevision = parseAllocationRevision(form);

    // Presentation-only pre-checks. They never decide whether the write happens — the
    // server refuses regardless — they just keep a submit the server would reject anyway
    // from coming back as one opaque line.
    const local = allocationErrors(null, rows);
    if (Object.keys(local.rows).length > 0 || local.form) {
      errors = local;
    } else if (availability === null) {
      // Refusing is the only safe answer: without the current set this save could only
      // reconstruct the untouched fields from the form, which is the forgeable path above.
      errors = {
        rows: {},
        form: 'Inventory could not be read, so the change was not saved — the fields this screen does not show could not be preserved. Try again.',
      };
    } else if (submittedRevision === undefined) {
      // No revision, or an unparseable one. Refuse rather than fall back to an
      // unconditional replace: inventory would accept the omission from an internal
      // caller, but this process holds only the staff credential (ADR-057), so a
      // submission without one is malformed rather than privileged — and treating it as
      // "just save it" would reinstate exactly the lost update this ticket closes.
      errors = {
        rows: {},
        form: 'This form was submitted without its revision, so nothing was saved. Reload the page and try again.',
      };
    } else {
      try {
        await replaceChannelAllocations(
          slotId,
          toAllocationRequest(staff.organizerId, rows, availability.channels, submittedRevision),
        );
        return { redirect: here };
      } catch (e) {
        if (e instanceof BlankedReleaseTime) {
          releaseErrors = {
            [e.channel]: 'To remove this release gate, tick “Remove this release gate”. Nothing was saved.',
          };
          errors = {
            rows: {},
            form: 'Nothing was saved. Clearing a release gate must be confirmed.',
          };
        } else if (e instanceof UnzonedReleaseTime) {
          // A row-level refusal, beside the field the operator must fix. NOTHING was
          // sent to inventory: returning early from toAllocationRequest is what stops
          // the full-set replace from clearing this channel's release gate, which is
          // what an omitted release_at would have done (ai-review [high]).
          releaseErrors = {
            [e.channel]:
              'Use RFC 3339 with a zone, e.g. 2026-09-18T19:30:00Z or 2026-09-18T15:30:00-04:00. ' +
              'At most six fractional-second digits.',
          };
          errors = {
            rows: {},
            form: 'Nothing was saved. One release time is not a zoned instant this form accepts.',
          };
        } else if (e instanceof UnknownAllocationChannel || e instanceof MissingAllocationChannel) {
          // The submitted set does not match this slot's current allocations — it names one
          // inventory does not hold, or omits one it does. Either the set changed while this
          // page was open, or the request did not come from this form. Either way the safe
          // answer is to refuse and re-read: this screen edits allocations, and creates and
          // deletes none, so an omission would be a silent deletion on the full-set replace.
          errors = {
            rows: {},
            form: `This slot’s allocations changed since this page was loaded, so nothing was saved (“${e.channel}”). Reload to see the current set.`,
          };
        } else if (e instanceof InventoryApiError) {
          errors = allocationErrors({ error: e.message, code: e.code, channel: e.channel }, rows);
        } else if (e instanceof AmbiguousMutationError) {
          errors = {
            rows: {},
            form: 'Inventory may have saved this allocation set, but its response could not be verified. Reload and reconcile the current allocations before retrying.',
          };
        } else {
          errors = {
            rows: {},
            form: 'Inventory could not be reached. Nothing was saved — try again.',
          };
        }
      }
    }
  }

  // The registry is a LOOKUP, NOT A CONSTRAINT (TKT-235 / ADR-024): a channel code needs no
  // registry row to sell, and codes recorded on live claims may name channels that were
  // never registered. So a registry miss marks the row, and never hides or disables it.
  // `null` means the read failed (TKT-602): the page then does not know which codes are
  // registered, so it marks no row and shows one notice. An empty set is a successful read.
  let registered: Set<string> | null = null;
  try {
    registered = new Set(
      (await listChannelsForOperator(staff.organizerAssertion, staff.organizerId)).map(
        (c: Channel) => c.code,
      ),
    );
  } catch {
    // A registry outage costs the registration markers only. Editing must still work, so
    // this is deliberately not `readFailed`.
    registered = null;
  }

  const stored: ChannelAvailability[] = availability?.channels ?? [];
  const seated = availability?.inventory_kind === 'seated';
  // The revision a form renders: the SUBMITTED one after a refusal, else the current one.
  const renderedRevision = String(submittedRevision ?? availability?.allocation_revision ?? '');

  // What the form renders: the submitted rows after a refusal, otherwise the stored set.
  const rows: AllocationRow[] =
    submitted ??
    allocationRowsFromAvailability(stored);

  /** Live consumption for a row, by channel code — held plus confirmed. */
  const consumption = new Map(stored.map((c) => [c.channel, { held: c.held, confirmed: c.confirmed }]));

  return {
    redirect: null,
    status, errors, releaseErrors, submitted, availability, readFailed, registered, stored, seated,
    renderedRevision, rows, consumption,
  };
}
