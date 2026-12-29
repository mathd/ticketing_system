// The sales-channel registry page without its HTML (TKT-236, TKT-325).
//
// One request in, and either a redirect or everything that the page renders out. The page
// decides nothing. Its header says why the form and the writes have this shape.
import { AmbiguousMutationError } from './upstream';
import {
  CatalogApiError,
  type Channel,
  createChannel,
  listChannelsForOperator,
  updateChannel,
} from './catalog';
import {
  type ChannelFormErrors,
  INVALID_CHANNEL_REVISION_MESSAGE,
  asChannelKind,
  checkboxChecked,
  classifyCatalogError,
  hasErrors,
  parseChannelRevision,
  validateSubmission,
} from './channel-form';
import type { StaffPrincipal } from './session';

export async function channelPage(
  request: Request,
  staff: StaffPrincipal,
  here: string,
) {
  let errors: ChannelFormErrors = { fields: {} };
  let submitted: Record<string, string> = {};
  let action = '';
  // Which form the errors belong to. Without this every refusal renders against
  // the CREATE form — so an overlong rename flagged the create field and copied
  // the attempted name into it, sending the operator to edit the wrong input
  // (ai-review). `null` on the create path; the channel id on a row action.
  let failedChannelId: string | null = null;
  // The optimistic token the refused form SUBMITTED, exactly as it arrived
  // (TKT-325, ADR-080). The failed row renders it back on BOTH of its forms, so a
  // second click is refused again. Rendering the fresh revision instead would let
  // that second click apply the change the refusal just stopped (TKT-250).
  let submittedToken = '';
  // "Review current channel" (A8): the row to show fresh, and the name the
  // operator tried, when the refused action was a rename.
  let reviewChannelId: string | null = null;
  let reviewName: string | null = null;

  if (request.method === 'POST') {
    const form = await request.formData();
    action = String(form.get('_action') ?? '');
    const field = (name: string) => String(form.get(name) ?? '');
    submitted = Object.fromEntries([...form.entries()].map(([k, v]) => [k, String(v)]));

    try {
      if (action === 'create') {
        const input = { code: field('code'), displayName: field('display_name'), kind: field('kind') };
        const local = validateSubmission(input);
        if (hasErrors(local)) {
          errors = local;
        } else {
          // `enabled` is omitted when the box is checked so the contract's
          // `default: true` applies, and sent explicitly as false when it is not.
          // An unchecked checkbox submits NOTHING — see checkboxChecked.
          const enabled = checkboxChecked(form.get('enabled'));
          await createChannel(staff.organizerAssertion, staff.organizerId, {
            code: input.code,
            displayName: input.displayName,
            kind: asChannelKind(input.kind)!,
            ...(enabled ? {} : { enabled: false }),
          });
          return { redirect: here };
        }
      } else if (action === 'update' || action === 'set-enabled') {
        // Both row forms send a FULL replacement — the endpoint has no partial
        // update — so the fields a form does not edit ride along in hidden
        // inputs taken from the rendered row (D6). The rename form edits the
        // display name and copies code, kind and enabled. The toggle form sends
        // the inverse of the rendered enabled and copies code, display name and
        // kind. What makes that safe is
        // the token beside them: catalog compares it under the row lock, and a
        // matching token means the stored row is the one this page rendered.
        //
        // The token is the SUBMITTED one, forwarded unchanged. This handler reads
        // nothing from catalog before the PUT: a token taken from a read made
        // while handling this request would be compared with itself and match
        // every time ("a precondition that cannot fail", TKT-250).
        failedChannelId = field('channel_id');
        submittedToken = field('expected_revision');
        const input = { code: field('code'), displayName: field('display_name'), kind: field('kind') };
        const expectedRevision = parseChannelRevision(form.get('expected_revision'));
        // The rename's name is validated locally; the toggle's name is a hidden
        // copy of the rendered row and is not the operator's input.
        const local = action === 'update' ? validateSubmission(input) : { fields: {} };
        if (hasErrors(local)) {
          errors = local;
        } else if (expectedRevision === undefined) {
          // Absent or malformed: no request. `Number('')` is 0, so a lenient
          // parse would match every never-edited channel (A2).
          errors = { fields: {}, form: INVALID_CHANNEL_REVISION_MESSAGE, review: true };
        } else {
          await updateChannel(staff.organizerAssertion, staff.organizerId, field('channel_id'), {
            code: input.code,
            displayName: input.displayName,
            kind: asChannelKind(input.kind)!,
            // A literal, not checkboxChecked: this comes from a HIDDEN input that
            // always submits, so "absent means false" does not apply and an empty
            // value would read as true. Only the create form has a real checkbox.
            // On the toggle form the value states which way the button goes.
            enabled: field('enabled') === 'true',
            expectedRevision,
          });
          return { redirect: here };
        }
      } else if (action === 'review') {
        // Read-only (A8): no token is read and updateChannel is not called. The
        // page below renders the row from the fresh read, with its fresh token,
        // so the operator sees the other change before deciding again.
        reviewChannelId = field('channel_id');
        reviewName = form.get('display_name') === null ? null : field('display_name');
      }
    } catch (e) {
      errors = e instanceof CatalogApiError
        ? classifyCatalogError(e.status, e.message, {
              code: String(submitted.code ?? ''),
              displayName: String(submitted.display_name ?? ''),
              kind: String(submitted.kind ?? ''),
            }, e.code)
        : e instanceof AmbiguousMutationError
          ? {
              fields: {},
              form: 'Catalog may have saved this channel change, but its response could not be verified. Reload and reconcile the channel list before retrying.',
            }
          : { fields: {}, form: 'Catalog could not be reached. The change was not saved — try again.' };
    }
  }

  // The read is inside its own error path: a catalog failure must render this
  // page's readable message, not abort SSR into a 500 that says nothing.
  let channels: Channel[] = [];
  let readFailed = false;
  try {
    channels = await listChannelsForOperator(staff.organizerAssertion, staff.organizerId);
  } catch {
    readFailed = true;
  }

  // The create form is re-filled only from a refused CREATE. A row action or a
  // review submits fields with the same names, and they must not land there.
  const val = (name: string) => (action === 'create' ? (submitted[name] ?? '') : '');
  // Create-form errors only. A row action's refusal belongs beside that row.
  const fieldError = (name: 'code' | 'display_name' | 'kind') =>
    failedChannelId === null ? errors.fields[name] : undefined;
  const rowFailed = (channelId: string) => failedChannelId === channelId && hasErrors(errors);
  // The refusal for one row, whichever field it landed on — the row has a single
  // editable input, so there is nowhere else for it to go.
  const rowError = (channelId: string) =>
    rowFailed(channelId)
      ? (errors.fields.display_name ?? errors.fields.code ?? errors.fields.kind ?? errors.form)
      : undefined;
  // The token a row's forms carry: the SUBMITTED one on a refused row, otherwise
  // the revision of the row as read for this render.
  const tokenFor = (channel: Channel) => (rowFailed(channel.id) ? submittedToken : String(channel.revision));
  // The rename input. The attempted name is kept only when the refused action was
  // a RENAME (A1), or when a review carries one back. After a refused toggle it
  // shows the current name: the toggle's hidden name is the stale snapshot, and
  // pre-filling it would let one habitual Rename click overwrite the other
  // operator's rename.
  const renameValue = (channel: Channel) => {
    if (rowFailed(channel.id) && action === 'update') return submitted.display_name ?? channel.display_name;
    if (reviewChannelId === channel.id && reviewName !== null) return reviewName;
    return channel.display_name;
  };
  // The review form carries the attempted name only after a refused rename.
  const reviewCarriesName = (channelId: string) => rowFailed(channelId) && action === 'update';

  return {
    redirect: null,
    errors, submitted, action, failedChannelId, reviewChannelId, channels, readFailed, val, fieldError,
    rowFailed, rowError, tokenFor, renameValue, reviewCarriesName,
  };
}
