package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	apispec "ticketing/services/payments/api"
	"ticketing/shared/contract"
)

// The contract declares both texts of the coded token refusal (TKT-661), and both texts of an expired
// charge window (TKT-703). Commerce compares the two members of each exactly and takes any other body for
// an ordinary error, so a producer that changes one text must fail here, not at Commerce.
func TestTheChargeContractPinsBothRefusalTexts(t *testing.T) {
	request := `{"organizer_id":"` + uuid.NewString() + `","order_id":"` + uuid.NewString() + `","buyer_id":"` + uuid.NewString() +
		`","amount":5600,"currency":"EUR","payment_token":"tok","settlement":{"face_value":5600,"passed_on":0,"absorbed":0,` +
		`"total_amount":5600,"currency":"EUR","fees":[]}}`
	for _, tc := range []struct {
		name     string
		produced int
		body     string
		want     int
	}{
		{"the coded refusal", 400, `{"error":"invalid payment token","code":"invalid_payment_token"}`, 400},
		{"an error without a code", 400, `{"error":"invalid charge"}`, 400},
		{"the code with another error", 400, `{"error":"other","code":"invalid_payment_token"}`, 500},
		{"the error with another code", 400, `{"error":"invalid payment token","code":"other"}`, 500},
		{"the expired window", 409, `{"error":"charge window expired; manual reconciliation required","code":"charge_window_expired"}`, 409},
		{"a conflict without a code", 409, `{"error":"payment operation in progress"}`, 409},
		{"the window code with another error", 409, `{"error":"other","code":"charge_window_expired"}`, 500},
		{"the window error with another code", 409, `{"error":"charge window expired; manual reconciliation required","code":"other"}`, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			producer := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.produced)
				_, _ = w.Write([]byte(tc.body))
			})
			h, err := contract.RequestValidator(apispec.Spec, producer, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/internal/charges", strings.NewReader(request))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "refusal-contract")
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("status = %d, want %d from the validator, body %s", res.Code, tc.want, res.Body.String())
			}
			// A refused request body also answers 400, so the producer's own bytes must come back.
			if tc.want == tc.produced && strings.TrimSpace(res.Body.String()) != tc.body {
				t.Fatalf("body = %s, want the producer's %s", res.Body.String(), tc.body)
			}
		})
	}
}
