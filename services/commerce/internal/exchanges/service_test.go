package exchanges

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peercred"
	commercestore "ticketing/services/commerce/internal/store"
)

// The sweep parks an exchange only for a refusal, so the drive must say which kind of failure it met.
func TestADriveReportsWhetherInventoryRefused(t *testing.T) {
	for _, tc := range []struct {
		status  int
		err     error
		refused bool
	}{
		{http.StatusConflict, nil, true},
		{http.StatusServiceUnavailable, nil, false},
		{http.StatusConflict, errors.New("connection reset"), false},
	} {
		s := New(Config{InventoryURL: "http://inventory", Call: func(context.Context, string, string, string, any, peercred.Kind) (int, []byte, error) {
			return tc.status, nil, tc.err
		}})
		got := s.DriveExchange(context.Background(), commercestore.ExchangeSwitch{ID: uuid.New(), SourceHoldID: uuid.New(), Quantity: 1, TicketsExchanged: true})
		if got.CapacityReturned || got.ReversalRefused != tc.refused {
			t.Errorf("status %d, err %v: %+v, want refused = %t", tc.status, tc.err, got, tc.refused)
		}
	}
}
