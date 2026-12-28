//go:build smoke

package store

import (
	"testing"

	"github.com/google/uuid"
)

// PostgreSQL has a different error code for a text column and for a jsonb column. Another refused write must not be
// taken for bad text.
func TestTextWithANulIsUnstorable(t *testing.T) {
	ctx, db, st := seasonSmokeStore(t)
	org := seedChannelOrganizer(ctx, t, db, "nul-text")
	if _, err := st.CreateVenue(ctx, VenueInput{OrganizerID: org, Name: "a\x00b", GACapacity: 10}); !IsUnstorableText(err) {
		t.Errorf("text column: err = %v, want unstorable text", err)
	}
	if _, err := st.CreateEvent(ctx, EventInput{OrganizerID: org, Name: map[string]string{"en": "a\x00b", "fr": "a"}}); !IsUnstorableText(err) {
		t.Errorf("jsonb column: err = %v, want unstorable text", err)
	}
	if _, err := st.CreateVenue(ctx, VenueInput{OrganizerID: org, Name: "a", GACapacity: -1}); err == nil || IsUnstorableText(err) {
		t.Errorf("a refused capacity: err = %v, want another error", err)
	}
	if _, err := st.CreateVenue(ctx, VenueInput{OrganizerID: uuid.New(), Name: "a", GACapacity: 10}); err == nil || IsUnstorableText(err) {
		t.Errorf("an unknown organizer: err = %v, want another error", err)
	}
}
