package store

import "testing"

// recordOffline is a pure choice, so every state is here. The smoke tests prove what is written.
func TestRecordOffline(t *testing.T) {
	quarantined := func(eventType string, pass bool) offlineRecord {
		return offlineRecord{eventType: eventType, quarantine: true, policyAlarms: pass, outcome: ReconcileRecorded}
	}
	for _, tc := range []struct {
		name      string
		state     offlineState
		direction AdmissionEventType
		want      offlineRecord
	}{
		{"first admission", offlineState{chainValid: true}, AdmissionEntry, offlineRecord{eventType: "redeemed", outcome: ReconcileRecorded}},
		{"first admission of a refunded ticket", offlineState{chainValid: true, refunded: true}, AdmissionEntry,
			offlineRecord{eventType: "redeemed", conflictAlarm: true, outcome: ReconcileRecorded}},
		{"first admission of an exchanged ticket", offlineState{chainValid: true, exchanged: true}, AdmissionEntry,
			offlineRecord{eventType: "redeemed", conflictAlarm: true, outcome: ReconcileRecorded}},
		{"second admission", offlineState{chainValid: true, admitted: true}, AdmissionEntry,
			offlineRecord{eventType: "duplicate_admit", conflictAlarm: true, outcome: ReconcileConflict}},
		{"second admission of a voided ticket", offlineState{chainValid: true, admitted: true, refunded: true, exchanged: true}, AdmissionEntry,
			offlineRecord{eventType: "duplicate_admit", conflictAlarm: true, outcome: ReconcileConflict}},
		{"broken chain", offlineState{}, AdmissionEntry, quarantined("redeemed", false)},
		{"pass entry", offlineState{pass: true, chainValid: true}, AdmissionEntry, offlineRecord{eventType: "entry", policyAlarms: true, outcome: ReconcileRecorded}},
		{"pass exit", offlineState{pass: true, chainValid: true}, AdmissionExit, offlineRecord{eventType: "exit", policyAlarms: true, outcome: ReconcileRecorded}},
		{"pass entry on a broken chain", offlineState{pass: true}, AdmissionEntry, quarantined("entry", true)},
		{"pass exit on a broken chain", offlineState{pass: true}, AdmissionExit, quarantined("exit", true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordOffline(tc.state, tc.direction); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
