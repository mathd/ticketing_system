// The seat-map authoring page of one venue without its HTML (TKT-102 to TKT-105).
//
// One request in, and either a redirect or everything that the page renders out. The page
// decides nothing. Its header says why the form and the writes have this shape.
import { AmbiguousMutationError } from './upstream';
import {
  addSeatMapRow,
  addSeatMapSeat,
  addSeatMapSection,
  createSeatMap,
  editSeatMap,
  getSeatMapGeometry,
  getVenue,
  listSeatMapVersions,
  listVenueSeatMaps,
  publishSeatMap,
  updateVenueGaCapacity,
  type SeatMapEdit,
  type SeatMapGeometry,
  type SeatMapVersionHistory,
} from './catalog';
import type { StaffPrincipal } from './session';

export async function venuePage(
  request: Request,
  staff: StaffPrincipal,
  venueId: string,
  here: string,
) {
  const url = new URL(request.url);
  let error: string | null = null;
  // The map to show after this request: form-supplied on POST, query param on GET.
  let selectedId = url.searchParams.get('map');

  if (request.method === 'POST') {
    const form = await request.formData();
    const action = form.get('_action');
    const mapId = String(form.get('map_id') ?? '');
    if (mapId) selectedId = mapId;
    try {
      if (action === 'create-map') {
        const m = await createSeatMap(
          venueId,
          String(form.get('name') ?? ''),
          staff.organizerAssertion,
          // An unchecked checkbox is absent from the form data, which is exactly the
          // default this rule wants (ADR-041).
          form.get('orphan_prevention') === 'on',
        );
        return { redirect: `${here}?map=${m.id}` };
      } else if (action === 'add-section') {
        await addSeatMapSection(
          mapId,
          { name: String(form.get('name') ?? ''), position: Number(form.get('position')) },
          staff.organizerAssertion,
        );
        return { redirect: `${here}?map=${mapId}` };
      } else if (action === 'add-row') {
        await addSeatMapRow(
          mapId,
          {
            section_id: String(form.get('section_id') ?? ''),
            label: String(form.get('label') ?? ''),
            position: Number(form.get('position')),
          },
          staff.organizerAssertion,
        );
        return { redirect: `${here}?map=${mapId}` };
      } else if (action === 'add-seat') {
        await addSeatMapSeat(
          mapId,
          {
            row_id: String(form.get('row_id') ?? ''),
            label: String(form.get('label') ?? ''),
            position: Number(form.get('position')),
          },
          staff.organizerAssertion,
        );
        return { redirect: `${here}?map=${mapId}` };
      } else if (action === 'publish-map') {
        await publishSeatMap(mapId, staff.organizerAssertion);
        return { redirect: `${here}?map=${mapId}` };
      } else if (action === 'edit-map') {
        // The React editor serializes the full replacement geometry into `geometry`.
        const edit = JSON.parse(String(form.get('geometry') ?? '{}')) as SeatMapEdit;
        const nv = await editSeatMap(
          mapId,
          edit,
          staff.organizerId,
          venueId,
          staff.organizerAssertion,
        );
        // Show the NEW version after a successful edit.
        return { redirect: `${here}?map=${nv.id}` };
      } else if (action === 'set-ga') {
        await updateVenueGaCapacity(venueId, Number(form.get('ga_capacity')), staff.organizerAssertion);
        return { redirect: here };
      }
    } catch (e) {
      error = e instanceof AmbiguousMutationError
        ? 'Catalog may have saved this venue change, but its response could not be verified. Reload and reconcile the venue before retrying.'
        : `Could not save: ${e instanceof Error ? e.message : 'request failed'}`;
    }
  }

  const venue = await getVenue(venueId, staff.organizerId);
  const maps = await listVenueSeatMaps(venueId);
  let geometry: SeatMapGeometry | null = null;
  let versions: SeatMapVersionHistory | null = null;
  if (selectedId) {
    try {
      geometry = await getSeatMapGeometry(selectedId);
    } catch {
      geometry = null;
    }
    try {
      versions = await listSeatMapVersions(selectedId, staff.organizerId, venueId);
    } catch {
      versions = null;
    }
  }
  const isPublished = geometry?.map.status === 'published';
  // Flatten rows for the add-seat select: each option needs section + row context.
  const rowOptions =
    geometry?.sections.flatMap((s) =>
      (s.rows ?? []).map((r) => ({ id: r.id, label: `${s.name} / ${r.label}` })),
    ) ?? [];

  return {
    redirect: null,
    error, selectedId, venue, maps, geometry, versions, isPublished, rowOptions,
  };
}
