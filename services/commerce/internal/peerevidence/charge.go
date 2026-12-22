package peerevidence

import "ticketing/services/commerce/internal/exactcall"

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

// IsChargeCapture reports that raw, the body of a 200 answer to a charge, is one ChargeResult that
// says captured. A 200 alone is not that proof: a Payments build that does not know a recorded
// status answers 200 with that status. The payment id and the replay flag are required members, so
// a body without them is not from the charge endpoint. Only a replay omits the sequence.
func IsChargeCapture(raw []byte) bool {
	var body struct {
		Status    member[string] `json:"status"`
		PaymentID member[string] `json:"payment_id"`
		Replay    member[bool]   `json:"replay"`
		Sequence  member[int64]  `json:"sequence"`
	}
	return exactcall.Decode(raw, &body) == nil &&
		body.Status.Value == "captured" && wireUUID(body.PaymentID.Value) && body.Replay.Set
}
