package peerevidence

import "testing"

// Each refused row changes one property of the accepted body.
func TestChargeRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"coded", `{"error":"invalid payment token","code":"invalid_payment_token"}`, true},
		{"missing error", `{"code":"invalid_payment_token"}`, false},
		{"null error", `{"error":null,"code":"invalid_payment_token"}`, false},
		{"other error", `{"error":"invalid charge","code":"invalid_payment_token"}`, false},
		{"missing code", `{"error":"invalid payment token"}`, false},
		{"other code", `{"error":"invalid payment token","code":"sold_out"}`, false},
		{"duplicate code", `{"error":"invalid payment token","code":"sold_out","code":"invalid_payment_token"}`, false},
		{"case alias", `{"error":"invalid payment token","Code":"invalid_payment_token"}`, false},
		{"unknown member", `{"error":"invalid payment token","code":"invalid_payment_token","status":"declined"}`, false},
		{"trailing content", `{"error":"invalid payment token","code":"invalid_payment_token"}{}`, false},
	} {
		if got := IsChargeRefusal([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: refusal = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// The accepted bodies are the two that Payments writes for a capture: the first answer and the
// replay from the record.
func TestChargeCapture(t *testing.T) {
	const (
		captured  = `"status":"captured"`
		paymentID = `"payment_id":"7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"`
		both      = captured + `,` + paymentID
	)
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"fresh capture", `{` + both + `,"sequence":7,"replay":false}` + "\n", true},
		{"replayed capture", `{` + both + `,"replay":true}` + "\n", true},
		{"older build, refused token", `{"status":"invalid_instrument",` + paymentID + `,"replay":true}`, false},
		{"missing status", `{` + paymentID + `,"replay":true}`, false},
		{"null status", `{"status":null,` + paymentID + `,"replay":true}`, false},
		{"missing payment id", `{` + captured + `,"replay":true}`, false},
		{"null payment id", `{` + captured + `,"payment_id":null,"replay":true}`, false},
		{"malformed payment id", `{` + captured + `,"payment_id":"7f1c1f3e","replay":true}`, false},
		{"missing replay", `{` + both + `}`, false},
		{"null replay", `{` + both + `,"replay":null}`, false},
		{"null sequence", `{` + both + `,"sequence":null,"replay":false}`, false},
		{"unknown member", `{` + both + `,"replay":true,"fact_id":"7f1c1f3e-8f53-4b0c-9a51-0f8f0b2f5e11"}`, false},
		{"trailing content", `{` + both + `,"replay":true}{}`, false},
		{"empty body", ``, false},
	} {
		if got := IsChargeCapture([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: capture = %t, want %t", tc.name, got, tc.want)
		}
	}
}
