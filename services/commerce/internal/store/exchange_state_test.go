package store

import "testing"

func TestTheStateOfASettledExchangeNamesWhatItOwes(t *testing.T) {
	for want, ex := range map[string]Exchange{
		"switch_pending":   {},
		"capacity_pending": {TicketsExchanged: true},
		"completed":        {TicketsExchanged: true, CapacityReturned: true},
		"abandoned":        {Abandoned: true},
	} {
		if got := ex.SettledState(); got != want {
			t.Errorf("%+v = %s, want %s", ex, got, want)
		}
	}
}
