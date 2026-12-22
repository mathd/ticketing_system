// Package peercred names the credential that a Commerce call to another service sends (ADR-090).
//
// The call site names the kind. The configured URL never chooses it: two peers can share a host
// or a URL prefix, and a rule that reads the URL then sends the Payments credential to Inventory.
package peercred

import (
	"fmt"

	"ticketing/services/commerce/internal/exactcall"
)

// Kind is the credential that one call sends.
type Kind uint8

const (
	unset Kind = iota // the zero value: Authorize refuses it
	// None is for a public route. The call sends no internal-token header.
	None
	// Internal opens the internal routes of Catalog, Inventory and Access.
	Internal
	// Payments opens the internal routes of Payments, and nothing else (ADR-071 §5).
	Payments
)

func (k Kind) String() string {
	switch k {
	case None:
		return "public service"
	case Internal:
		return "internal service"
	case Payments:
		return "payments"
	default:
		return "unset credential kind"
	}
}

// Tokens holds the value of each credential.
type Tokens struct{ internal, payments string }

// NewTokens resolves the values once. An empty payments value takes the internal one, so a
// server that has no separate Payments credential still authenticates. cmd/commerce refuses to
// start without a distinct one.
func NewTokens(internal, payments string) Tokens {
	if payments == "" {
		payments = internal
	}
	return Tokens{internal: internal, payments: payments}
}

// Authorize sets the credential of kind k on r. For the zero value and an unknown value it
// returns an error and changes nothing, and the caller must not send r.
func (t Tokens) Authorize(r *exactcall.Request, k Kind) error {
	switch k {
	case None:
		r.NoCredential = true
	case Internal:
		r.Credential = t.internal
	case Payments:
		r.Credential = t.payments
	default:
		return fmt.Errorf("peer call names no credential (%s %d)", k, uint8(k))
	}
	return nil
}
