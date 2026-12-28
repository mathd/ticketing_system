package peerevidence

import (
	"net/http"

	"ticketing/services/commerce/internal/exactcall"
)

// IsChargeRefusal reports that raw is exactly the body of a token refusal that Payments recorded as
// the final result of the charge. A Payments build from before TKT-687 also refuses a token without a
// code, and that answer says nothing about an earlier attempt.
func IsChargeRefusal(raw []byte) bool {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	return exactcall.Decode(raw, &body) == nil &&
		body.Error == "invalid payment token" && body.Code == "invalid_payment_token"
}

// IsChargeWindowExpired reports that raw is exactly the body of a charge that Payments can no longer send,
// because the provider can have forgotten its key (ADR-032, TKT-703). It is not a result: an earlier attempt
// can have moved money. It has its own comparison, apart from IsChargeRefusal, which decides a hold release.
func IsChargeWindowExpired(raw []byte) bool {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	return exactcall.Decode(raw, &body) == nil &&
		body.Error == "charge window expired; manual reconciliation required" && body.Code == "charge_window_expired"
}

// IsChargeCapture reports that raw, the body of a 200 answer to a charge, is one ChargeResult that
// says captured. A 200 alone is not that proof: a Payments build that does not know a recorded
// status answers 200 with that status. The payment id and the replay flag are required members, so
// a body without them is not from the charge endpoint. Only a replay omits the sequence.
func IsChargeCapture(raw []byte) bool { return chargeResult(raw) == "captured" }

// RefusedCharge returns the outcome when an answer to a charge says that Payments recorded a final refusal: declined,
// timeout or invalid_instrument. No money moved under that key, and none can move later. Every other answer returns "",
// and it proves nothing.
func RefusedCharge(status int, raw []byte) string {
	switch {
	case status == http.StatusPaymentRequired && chargeResult(raw) == "declined":
		return "declined"
	case status == http.StatusRequestTimeout && chargeResult(raw) == "timeout":
		return "timeout"
	case status == http.StatusBadRequest && IsChargeRefusal(raw):
		return "invalid_instrument"
	}
	return ""
}

// chargeResult returns the status of one ChargeResult, or "" when raw is not one.
func chargeResult(raw []byte) string {
	var body struct {
		Status    member[string] `json:"status"`
		PaymentID member[string] `json:"payment_id"`
		Replay    member[bool]   `json:"replay"`
		Sequence  member[int64]  `json:"sequence"`
	}
	if exactcall.Decode(raw, &body) != nil || !wireUUID(body.PaymentID.Value) || !body.Replay.Set {
		return ""
	}
	return body.Status.Value
}
