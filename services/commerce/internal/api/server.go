package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	apispec "ticketing/services/commerce/api"
	"ticketing/services/commerce/internal/accessadmission"
	"ticketing/services/commerce/internal/checkout"
	commerceevents "ticketing/services/commerce/internal/events"
	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/exchanges"
	"ticketing/services/commerce/internal/exchangeunwind"
	"ticketing/services/commerce/internal/peercred"
	"ticketing/services/commerce/internal/refunds"
	commercestore "ticketing/services/commerce/internal/store"
	"ticketing/shared/contract"
	"ticketing/shared/httpx"
	"ticketing/shared/organizerassertion"
)

type Server struct {
	db                                           *sql.DB
	client                                       *http.Client
	catalogURL, inventoryURL, paymentsURL, token string
	// The back office's commerce credential (TKT-194); see staff_credential.go.
	staffWriteToken string
	// organizerAssertions verifies catalog's organizer assertion with catalog's
	// PUBLIC keys (TKT-287). It can check an assertion and cannot mint one. Nil
	// refuses every staff operation.
	organizerAssertions *organizerassertion.Verifier
	// tokens holds the credentials that `call` sends. Each call site names its kind (ADR-090).
	// Payments has its own credential because one value shared by five services meant a
	// compromise anywhere reached charge, void and refund (ai-review S8). `token` above is the
	// shared internal value that the inbound checks read.
	tokens peercred.Tokens
	// The HMAC key for customer checkout assertions (TKT-221); see assertion.go.
	// Commerce-only, and main.go refuses to start when it equals either other
	// credential.
	assertionKey customerAssertionKey
	// accessURL drives the ticket-voiding half of a refund reversal (TKT-157). Empty
	// leaves the obligation outstanding rather than failing the refund — the money has
	// already moved by then.
	accessURL string
	// publicURL is the buyer-facing origin password-reset links are built from
	// (TKT-226). Server-configured and never derived from a request: a link base taken
	// from the Host header lets a caller mail a victim a genuine reset link pointing at
	// the attacker's site. Mirrors access's PUBLIC_BASE_URL.
	publicURL string
	// checkouts sells a held reservation for the public and the partner route.
	checkouts *checkout.Service
	// refunds is the one unit of work for refunding an order, shared with the
	// event-cancellation bulk runner (TKT-159).
	refunds *refunds.Service
	// exchanges settles an exchange and discharges its capacity obligation. Shared with the sweep
	// (internal/reversal) so the callback and the backstop cannot drift (TKT-259).
	exchanges *exchanges.Service
	// accessAdmission is the credentialed, no-redirect caller of Access's admission read.
	accessAdmission accessadmission.Caller
	// limiters bound the public, credential-free customer surface (TKT-224,
	// ADR-051). In-process and per-replica — see shared/ratelimit's package doc
	// for exactly what that does and does not bound.
	//
	// Reached through lim(), never directly. Plenty of tests build `&Server{}` as a
	// literal, and a nil check that treated "no limiter" as "allow" would make every
	// such construction silently unlimited — a guard that cannot see, which is the
	// failure mode this repo has already written down twice. lim() builds the real
	// thing instead, so the default is enforcement.
	limiters *customerLimiters
	limOnce  sync.Once
}

// ServerConfig contains every dependency and setting fixed for a server's lifetime.
type ServerConfig struct {
	DB                   *sql.DB
	Client               *http.Client
	CatalogURL           string
	InventoryURL         string
	PaymentsURL          string
	AccessURL            string
	PublicURL            string
	InternalToken        string
	PaymentsToken        string
	StaffWriteToken      string
	OrganizerAssertions  *organizerassertion.Verifier
	CustomerAssertionKey string
	Publisher            commerceevents.Publisher
	MoneyEvidence        exchanges.MoneyEvidence
}

type unwindMoneyEvidence struct{ payments exchangeunwind.Payments }

func (e unwindMoneyEvidence) MoneyEvidence(ctx context.Context, ex commercestore.Exchange) (exchangeunwind.MoneyEvidence, error) {
	return exchangeunwind.New(nil, e.payments, nil).Evidence(ctx, commercestore.WedgedExchange{
		OrganizerID: ex.OrganizerID, SourceOrderID: ex.SourceOrderID, ID: ex.ID, BasisRecorded: true,
		DeltaAmount: ex.DeltaAmount, PaymentSourceKey: ex.PaymentSourceKey, ChargeAttempt: ex.ChargeAttempt,
	})
}

// NewMoneyEvidence applies the same evidence rule as the exchange unwind to the supplied
// read-only payments client.
func NewMoneyEvidence(payments exchangeunwind.Payments) exchanges.MoneyEvidence {
	return unwindMoneyEvidence{payments: payments}
}

func New(config ServerConfig) *Server {
	s := &Server{
		db:              config.DB,
		client:          config.Client,
		catalogURL:      strings.TrimSuffix(config.CatalogURL, "/"),
		inventoryURL:    strings.TrimSuffix(config.InventoryURL, "/"),
		paymentsURL:     strings.TrimSuffix(config.PaymentsURL, "/"),
		accessURL:       strings.TrimSuffix(config.AccessURL, "/"),
		publicURL:       strings.TrimSuffix(config.PublicURL, "/"),
		token:           config.InternalToken,
		tokens:          peercred.NewTokens(config.InternalToken, config.PaymentsToken),
		staffWriteToken: config.StaffWriteToken,
		assertionKey:    customerAssertionKey(config.CustomerAssertionKey),
	}
	s.organizerAssertions = config.OrganizerAssertions
	// Both Access admission reads (the exchange's pre-money check and the replacement refund
	// guard) use one caller that names the internal token and never follows a redirect
	// (TKT-498, R2-2, RA2-1).
	s.accessAdmission = accessadmission.NewCaller(config.Client, config.InternalToken)
	s.refunds = refunds.New(config.DB, s.call, s.accessAdmission, s.paymentsURL, s.accessURL, s.inventoryURL)
	s.exchanges = exchanges.New(exchanges.Config{DB: config.DB, Call: s.call, InventoryURL: s.inventoryURL, PaymentsURL: s.paymentsURL,
		AccessURL: s.accessURL, Admission: s.accessAdmission, Money: config.MoneyEvidence, Price: s.repriceExchangeTarget, HoldRoute: holdEndpoint})
	s.checkouts = checkout.New(config.DB, s.call, s.inventoryURL, s.paymentsURL, config.Publisher)
	s.limiters = newCustomerLimiters(nil)
	return s
}

// lim returns the rate limiters, building the real ones on first use if the
// Server was constructed as a literal rather than through New. Never returns nil —
// see the field comment for why "nil means allow" is not an option.
func (s *Server) lim() *customerLimiters {
	s.limOnce.Do(func() {
		if s.limiters == nil {
			s.limiters = newCustomerLimiters(nil)
		}
	})
	return s.limiters
}

// WithClock replaces the limiters' time source. Tests only — production passes
// nil to New and gets time.Now. It rebuilds rather than mutates, so a test always
// starts from empty buckets, and it consumes limOnce so a later lim() cannot
// discard the injected clock.
func (s *Server) WithClock(now func() time.Time) *Server {
	s.limiters = newCustomerLimiters(now)
	s.limOnce.Do(func() {})
	return s
}

// Refunds exposes the shared refund unit of work so the event-cancellation bulk runner
// (TKT-159) refunds through exactly the same protocol the staff endpoint does, rather than
// composing a second money path.
func (s *Server) Refunds() *refunds.Service { return s.refunds }

// Exchanges exposes the shared exchange discharge unit to cmd/commerce, which hands it to
// the sweep. The sweep drives only this — it must never be able to move money or mark a
// switch, and a port with one method is a stronger guarantee of that than a comment.
func (s *Server) Exchanges() *exchanges.Service { return s.exchanges }

// registerRoutes is separate from Router so a test can WALK the real route
// inventory (TKT-194). The credential enumeration proving that the back
// office's token opens only the internal operations it should is only as good as its
// knowledge of which operations exist, and a hand-maintained list cannot detect
// a route added after it was written.
func (s *Server) registerRoutes(r chi.Router) {
	// The on-sale write path (ai-review S7). Grouped for the same reason the
	// customer surface below is: a limiter attached route-by-route is a list
	// someone has to remember to extend, and the next write added here would
	// silently be the unlimited one.
	r.Group(func(r chi.Router) {
		r.Use(s.limitCheckoutSource)
		r.Post("/reservations", s.reserve)
		r.Post("/orders", s.checkout)
	})
	r.Get("/orders/{id}", s.getOrder)
	// Public, credential-free, and deliberately NOT under /internal/ (TKT-220,
	// ADR-049): the storefront that renders these forms holds no service token,
	// and the gateway edge-denies /api/commerce/internal/ by construction.
	//
	// Grouped so the per-source limiter (TKT-224, ADR-051) wraps ALL of them at
	// once. A limiter attached route-by-route is a list someone has to remember to
	// extend, and the next public customer operation would silently be the
	// unlimited one — the hand-maintained-inventory defect this file already
	// carries a note about at registerRoutes. The per-SUBJECT half cannot live
	// here: it needs the decoded body, so it runs inside each handler.
	r.Group(func(r chi.Router) {
		r.Use(s.limitSource)
		r.Post("/customers", s.registerCustomer)
		r.Post("/customers/authenticate", s.authenticateCustomer)
		// Password recovery (TKT-226). Public for the same reason the two above are: the
		// caller is by definition someone who cannot sign in, so no credential exists to
		// present. STATIC segments under /customers — chi prefers static over a parameter,
		// so neither is read as a customer id, and a routing test asserts it.
		r.Post("/customers/password-reset", s.requestPasswordReset)
		r.Post("/customers/password-reset/complete", s.completePasswordReset)
		// TKT-223's claim. In scope for TKT-224 because the ONLY proof of ownership it
		// takes is an order reference (ADR-049 § TKT-223 amendment), so unbounded
		// attempts are a guessing surface. It moved into this group for that reason
		// alone; it is still a STATIC segment under the same prefix as
		// `GET /orders/{id}` above, chi still prefers static over a parameter, and the
		// routing test that asserts so — rather than assuming it — still covers it
		// from here.
		r.Post("/orders/claim", s.claimGuestOrder)
	})
	// The wallet (TKT-222). Public surface, identified by the assertion — the
	// storefront still holds no service credential.
	r.Get("/customers/{id}/orders", s.listCustomerOrders)
	// The partner surface (TKT-240). NOT under /internal/: a reseller is an
	// external caller and reaches these from the edge, which is exactly why the
	// guard is a declared `security:` the validator enforces rather than a header
	// compared in a handler (ADR-043).
	r.Get("/partners/availability", s.partnerAvailability)
	r.Post("/partners/reservations", s.partnerReserve)
	r.Post("/partners/orders", s.partnerConfirm)
	// The staff order read (TKT-201). A GET beside the writes on the same order, behind
	// the same inline guard, and NOT a widening of the public GET /orders/{id} above.
	r.Get("/internal/orders/{id}", s.staffOrderDetail)
	r.Get("/internal/orders/{id}/seats", s.internalOrderSeats)
	r.Post("/internal/orders/{id}/refunds", s.refundOrder)
	// TKT-171: the comped-order reversal. Beside the refund because it is the same
	// staff decision on an order with no money leg, not a different subsystem.
	r.Post("/internal/orders/{id}/voids", s.voidOrder)
	r.Post("/internal/slots/{id}/cancellation-refunds", s.createCancellationRefundRun)
	r.Get("/internal/cancellation-refunds/{id}", s.getCancellationRefundReport)
	r.Post("/internal/orders/{id}/unclaim", s.unclaimOrder)
	r.Post("/internal/orders/{id}/exchanges", s.exchangeOrder)
	r.Post("/internal/exchanges/{id}/tickets-switched", s.exchangeTicketsSwitched)
	r.Get("/internal/buyers/{id}/delivery-email", s.deliveryEmail)
	r.Post("/internal/operational-holds/{id}/convert", s.convertOperational)
	r.Post("/internal/group-reservations/{id}/draw-down", s.drawDownGroupReservation)
}

func (s *Server) Router(log *slog.Logger, validateResponses bool) http.Handler {
	r := chi.NewRouter()
	r.Get("/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "public, max-age=300, s-maxage=300")
		_, _ = w.Write(apispec.Spec)
	})
	s.registerRoutes(r)
	// WithSecurity, because the partner surface's guard is DECLARED in the
	// contract and enforced here rather than compared in a handler (ADR-043,
	// TKT-240). The customer surface is unaffected: it declares no security, so
	// the authentication func is never consulted for it.
	validated, err := contract.RequestValidatorWithSecurity(apispec.Spec, r, log, validateResponses,
		func(w http.ResponseWriter, req *http.Request, msg string, status int) {
			// A refused partner credential gets the 401 the contract declares, with
			// a body that says nothing about which failure it was. Everything else
			// keeps the shared helper's representation.
			//
			// Matching on the PATH rather than on the status alone: 401 is also the
			// customer assertion's refusal on /orders, and that operation declares
			// its own meaning for it (a forged assertion is not a missing partner
			// credential). Only the partner surface is rewritten here.
			if status == http.StatusUnauthorized && strings.HasPrefix(req.URL.Path, "/partners/") {
				write(w, http.StatusUnauthorized, map[string]string{"error": "partner credential is not recognised"})
				return
			}
			// Restore 405 for a wrong method. Supplying ANY error handler switches
			// the shared helper from its legacy hook to ErrorHandlerWithOpts, and
			// that hook hard-codes 404 for EVERY route-lookup failure where the
			// legacy one distinguishes routers.ErrMethodNotAllowed as 405
			// (shared/contract/http.go documents the trap; this ticket walked
			// into it anyway). Without this, adding the partner surface silently
			// changed wrong-method responses on every pre-existing commerce
			// operation -- a platform-wide regression, found by ai-review and
			// confirmed by running both revisions: GET /reservations answered 405
			// on origin/main and 404 here.
			//
			// Matched on the MESSAGE rather than on routers.ErrMethodNotAllowed,
			// and that is a limitation of the shared helper rather than a choice:
			// contract.RequestValidatorWithSecurity flattens the error to
			// err.Error() before this callback sees it (shared/contract/http.go),
			// so errors.Is is not available here. The upstream cause is
			// nethttp-middleware's performRequestValidationForErrorHandlerWithOpts,
			// which hard-codes StatusNotFound whenever the route is nil and thereby
			// discards the ErrMethodNotAllowed the router did report.
			//
			// The string is kin-openapi's routers.ErrMethodNotAllowed.Error(), a
			// package-level sentinel rather than a formatted message, so it is as
			// stable as that dependency's public API. It is still a string compare,
			// and the honest mitigation is that TestWrongMethodStillAnswers405
			// drives the REAL router: a dependency bump that changes the text turns
			// that test red rather than silently restoring the 404 regression.
			//
			// The better fix is to widen the helper to pass the error through, so
			// every service can use errors.Is. That is a shared-package change and
			// does not belong in this ticket.
			if status == http.StatusNotFound && strings.Contains(msg, "method not allowed") {
				write(w, http.StatusMethodNotAllowed, map[string]string{"error": msg})
				return
			}
			// Everything else keeps the shape the shared helper's own default
			// produces, byte for byte -- {"error": <validator message>} with
			// Cache-Control: no-store.
			write(w, status, map[string]string{"error": msg})
		}, s.authenticatePartner)
	if err != nil {
		panic(err)
	}
	// The slot the authentication func fills. Installed OUTSIDE the validator
	// because the validator runs before any middleware the chi router carries.
	return withPartnerScopeSlot(validated)
}

var write = httpx.WriteJSONNoStore

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if httpx.DecodeJSON(w, r, v, 1<<20) != nil {
		write(w, 400, map[string]string{"error": "invalid body"})
		return false
	}
	return true
}

// call sends one request to another service. kind names the credential, and an unset kind sends
// nothing. A redirect, a cut body and an oversize body are errors, never an answer of the peer
// (ADR-090), so each caller must check the error before the status.
func (s *Server) call(ctx context.Context, method, url, key string, in any, kind peercred.Kind) (int, []byte, error) {
	req := exactcall.Request{Peer: kind.String(), Method: method, URL: url, IdempotencyKey: key, MaxBody: maxUpstreamResponseBytes}
	if in != nil {
		body, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		req.JSONBody = body
	}
	if err := s.tokens.Authorize(&req, kind); err != nil {
		return 0, nil, err
	}
	return exactcall.Send(ctx, s.client, req)
}

// maxUpstreamResponseBytes bounds a sibling service's response body. The client's
// timeout bounds how LONG a call may take, not how MANY bytes it returns, so a
// sibling streaming steadily inside its deadline allocated without a ceiling —
// on checkout and on recovery, in a process holding other orders' claims.
//
// 8 MiB is well above the largest real response here (a wallet or refund listing)
// and well below what threatens the process. Refusing an oversize body returns an
// error from call(), and every caller treats a call() error as ambiguous: the
// charge path marks the payment unknown rather than declining it. That direction
// is deliberate — a body we would not read is a body we cannot classify, and a
// terminal outcome invented from one is how a captured payment is recorded as a
// failure.
const maxUpstreamResponseBytes int64 = 8 << 20

type price struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}
type offer struct {
	ID            uuid.UUID `json:"id"`
	OrganizerID   uuid.UUID `json:"organizer_id"`
	PerformanceID uuid.UUID `json:"performance_id"`
	Price         price     `json:"price"`
}
type checkoutRequest struct {
	ReservationID uuid.UUID `json:"reservation_id"`
	Name          string    `json:"name"`
	Email         string    `json:"email"`
	PaymentToken  string    `json:"payment_token"`
}

type reservation struct {
	ID, OrganizerID, HoldID, BuyerID, SlotID, TicketTypeID uuid.UUID
	Quantity                                               int32
	// Amount is the GROSS charge; FaceValue is the face alone. TKT-215 split
	// them because the exchange delta needs one and the PSP needs the other.
	Amount, FaceValue int64
	Currency, Status  string
	// FeeSnapshot is the verbatim fee resolution persisted at reserve time.
	// NULL on a pre-TKT-215 or staff-created reservation.
	FeeSnapshot []byte
}

type scopedReservation struct {
	reservation
	ChannelCode string
	IsSeated    bool
}

// loadPublicCheckout loads a reservation for public checkout, refusing any partner reservation.
func (s *Server) loadPublicCheckout(ctx context.Context, id uuid.UUID) (reservation, error) {
	var x reservation
	err := s.db.QueryRowContext(ctx, `SELECT id,organizer_id,hold_id,buyer_id,slot_id,ticket_type_id,quantity,total_amount,face_value_amount,currency,status,fee_resolution_snapshot FROM reservations WHERE id=$1 AND reseller_id IS NULL`, id).Scan(&x.ID, &x.OrganizerID, &x.HoldID, &x.BuyerID, &x.SlotID, &x.TicketTypeID, &x.Quantity, &x.Amount, &x.FaceValue, &x.Currency, &x.Status, &x.FeeSnapshot)
	return x, err
}

// loadPartnerReservation loads a reservation scoped to the authenticated partner's
// organizer, channel, and reseller.
func (s *Server) loadPartnerReservation(ctx context.Context, id, organizerID, resellerID uuid.UUID, channelCode string) (scopedReservation, error) {
	var x scopedReservation
	err := s.db.QueryRowContext(ctx,
		`SELECT id,organizer_id,hold_id,buyer_id,slot_id,ticket_type_id,quantity,total_amount,face_value_amount,currency,status,fee_resolution_snapshot,channel_code,seat_identities IS NOT NULL
		 FROM reservations
		 WHERE id=$1 AND organizer_id=$2 AND channel_code=$3 AND reseller_id=$4`,
		id, organizerID, channelCode, resellerID,
	).Scan(
		&x.ID, &x.OrganizerID, &x.HoldID, &x.BuyerID, &x.SlotID, &x.TicketTypeID,
		&x.Quantity, &x.Amount, &x.FaceValue, &x.Currency, &x.Status, &x.FeeSnapshot,
		&x.ChannelCode, &x.IsSeated,
	)
	return x, err
}

func persistenceReadProblem(err error) (int, string) {
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, "not found"
	}
	return http.StatusServiceUnavailable, "temporarily unavailable"
}

func (s *Server) checkout(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	// Before the replay on purpose: an older order under such a key can share its payment operation
	// with another order, so checkout gives no stored answer for it (TKT-586).
	if commercestore.ReservedCheckoutKey(key) {
		write(w, 400, map[string]string{"error": "Idempotency-Key uses a reserved prefix"})
		return
	}
	var in checkoutRequest
	if !decode(w, r, &in) {
		return
	}
	// The payment token is OPAQUE here (ADR-032, ADR-069). Commerce checks that one was
	// supplied and forwards it verbatim; whether a provider will accept it is payments'
	// question, and payments already answers it in provider-neutral terms — the fake wraps
	// an unknown token in the port-level psp.ErrInvalidToken and the charge handler returns
	// 400 "invalid payment token" (ErrInvalidToken in payments/internal/api/server.go).
	//
	// This used to call fakepsp.ValidToken, so checkout accepted exactly the four tokens of
	// the LOCAL SIMULATOR and no Stripe PaymentMethod reference could survive it. That made
	// commerce stricter than its own published contract, which declares
	// `payment_token: {type: string, minLength: 1}` and no vocabulary at all.
	if in.ReservationID == uuid.Nil || strings.TrimSpace(in.Name) == "" ||
		!strings.Contains(in.Email, "@") || strings.TrimSpace(in.PaymentToken) == "" {
		write(w, 400, map[string]string{"error": "invalid checkout"})
		return
	}
	x, err := s.loadPublicCheckout(r.Context(), in.ReservationID)
	if err != nil {
		code, message := persistenceReadProblem(err)
		if code != http.StatusNotFound {
			slog.Default().ErrorContext(r.Context(), "load checkout reservation", "err", err)
			write(w, code, map[string]string{"error": message})
			return
		}
		write(w, code, map[string]string{"error": "reservation " + message})
		return
	}
	// The attribution, resolved BEFORE any order, payment or inventory work: a
	// forged assertion must cost nothing and leave nothing behind.
	//
	// Deliberately NOT part of the fingerprint below. The fingerprint decides
	// whether a replay is the same request, and an assertion carries an expiry —
	// so including it would turn a legitimate retry after a re-sign-in into a 409
	// conflict, which is not what the buyer changed.
	customer, err := customerFromRequest(s.assertionKey, r.Header.Get(assertionHeader), time.Now())
	if err != nil {
		// 401, and no order. NOT a silent downgrade to a guest checkout: that
		// would hide a failed attribution from the buyer, who would then not find
		// the purchase in their account with no error to point at. The message
		// says nothing about which part failed (assertion.go).
		write(w, http.StatusUnauthorized, map[string]string{"error": "invalid customer assertion"})
		return
	}
	s.sell(w, r, x, key, in, customer)
}

// sell runs the checkout of a reservation that the route admitted, and writes its answer.
func (s *Server) sell(w http.ResponseWriter, r *http.Request, x reservation, key string, in checkoutRequest, customer uuid.NullUUID) {
	out := s.checkouts.Checkout(r.Context(), x.sale(), checkout.Request{Key: key, Name: in.Name, Email: in.Email, PaymentToken: in.PaymentToken,
		Customer: customer, Settlement: func() (map[string]any, error) { return settlementPlanFromSnapshot(x) }})
	writeCheckout(w, out)
}

func (x reservation) sale() checkout.Sale {
	return checkout.Sale{ReservationID: x.ID, OrganizerID: x.OrganizerID, HoldID: x.HoldID, BuyerID: x.BuyerID, SlotID: x.SlotID,
		TicketTypeID: x.TicketTypeID, Quantity: x.Quantity, Amount: x.Amount, Currency: x.Currency}
}

// writeCheckout is the one place that turns a checkout outcome into an HTTP answer.
func writeCheckout(w http.ResponseWriter, o checkout.Outcome) {
	state := map[string]any{"order_id": o.OrderID, "status": o.Status}
	if o.Replay != nil {
		state["replay"] = *o.Replay
	}
	switch o.Answer {
	case checkout.Completed:
		write(w, 200, map[string]any{"order_id": o.OrderID, "guest_order_ref": o.GuestReference, "status": o.Status})
	case checkout.Pending:
		write(w, 202, state)
	case checkout.Declined:
		write(w, 402, state)
	case checkout.TimedOut:
		write(w, 408, state)
	case checkout.AwaitingReconciliation:
		write(w, 409, map[string]any{"error": "order awaiting payment reconciliation", "order_id": o.OrderID, "status": o.Status})
	case checkout.PaymentInProgress:
		write(w, 409, map[string]any{"order_id": o.OrderID, "status": "payment_in_progress",
			"error": "payment operation in progress; retry with the same idempotency key"})
	case checkout.HoldExpired:
		write(w, 409, map[string]string{"error": "hold expired"})
	case checkout.Conflict:
		write(w, 409, map[string]string{"error": "checkout conflicts with an existing request"})
	case checkout.Recovering:
		write(w, 409, map[string]string{"error": "this order is being recovered; retry shortly"})
	case checkout.InvalidPaymentToken:
		// No order_id: the Error schema of the contract does not declare one.
		write(w, 400, map[string]string{"error": "invalid payment token", "code": "invalid_payment_token"})
	case checkout.JournalUnavailable:
		write(w, 503, map[string]string{"error": "journal unavailable"})
	case checkout.IssuancePending:
		write(w, 503, map[string]string{"error": "ticket issuance pending; retry checkout"})
	default:
		write(w, 500, map[string]string{"error": o.Step})
	}
}

// convertOperational is the staff entry point for selling out of an operational hold
// (TKT-77 / ADR-023): resolve the offer through the existing catalog seam (no price
// override), have inventory carve a buyer hold out of the operational hold atomically,
// then persist the same reservation shape the public reserve path produces so the
// existing checkout completes it. Deterministic reservation identity + the forwarded
// idempotency key make a crash between the inventory commit and the reservation insert
// repairable by replaying the same request.
func (s *Server) convertOperational(w http.ResponseWriter, r *http.Request) {
	s.staffSale(w, r, "/internal/operational-holds/", "/convert", "reservation:op-convert:")
}

// drawDownGroupReservation is the staff entry point for selling out of a group/agency
// reservation (TKT-79 / ADR-027) — the same orchestration as convertOperational against
// inventory's draw-down operation, with its own reservation identity namespace.
func (s *Server) drawDownGroupReservation(w http.ResponseWriter, r *http.Request) {
	s.staffSale(w, r, "/internal/group-reservations/", "/draw-down", "reservation:group-draw-down:")
}

func (s *Server) staffSale(w http.ResponseWriter, r *http.Request, invPrefix, invAction, ns string) {
	// Fail closed on an unconfigured token; a bad token reads as 404 like deliveryEmail.
	if !httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.token) {
		write(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	sourceID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid hold id"})
		return
	}
	var in struct {
		OrganizerID  uuid.UUID `json:"organizer_id"`
		TicketTypeID uuid.UUID `json:"ticket_type_id"`
		Quantity     int32     `json:"quantity"`
		Actor        string    `json:"actor"`
		Reason       string    `json:"reason"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.OrganizerID == uuid.Nil || in.TicketTypeID == uuid.Nil || in.Quantity < 1 || in.Quantity > 50 {
		write(w, 400, map[string]string{"error": "invalid conversion request"})
		return
	}
	code, body, err := s.call(r.Context(), http.MethodGet, s.catalogURL+"/internal/ticket-types/"+in.TicketTypeID.String(), "", nil, peercred.Internal)
	if err != nil || code != 200 {
		write(w, 409, map[string]string{"error": "unknown ticket type"})
		return
	}
	var o offer
	if json.Unmarshal(body, &o) != nil || o.OrganizerID != in.OrganizerID || o.Price.Currency != "EUR" || o.Price.Amount < 0 || o.Price.Amount > math.MaxInt64/int64(in.Quantity) {
		write(w, 409, map[string]string{"error": "offer not sellable in EUR"})
		return
	}
	// slot_id makes ticket-type/slot agreement a precondition inside inventory's locked
	// transaction: a mismatch rejects with the operational hold untouched, instead of
	// discovering it after the carve has committed.
	convBody := map[string]any{"organizer_id": in.OrganizerID, "slot_id": o.PerformanceID, "quantity": in.Quantity, "ticket_type_id": in.TicketTypeID, "unit_amount": o.Price.Amount, "currency": o.Price.Currency, "actor": in.Actor, "reason": in.Reason}
	code, body, err = s.call(r.Context(), http.MethodPost, s.inventoryURL+invPrefix+sourceID.String()+invAction, key, convBody, peercred.Internal)
	if err != nil {
		write(w, 409, map[string]string{"error": "inventory unavailable"})
		return
	}
	if code == 404 || code == 409 {
		write(w, code, map[string]string{"error": "conversion rejected"})
		return
	}
	if code != 200 && code != 201 {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return
	}
	var conv struct {
		Hold struct {
			ID         uuid.UUID `json:"hold_id"`
			SlotID     uuid.UUID `json:"slot_id"`
			Status     string    `json:"status"`
			UnitAmount int64     `json:"unit_amount"`
			Currency   string    `json:"currency"`
			ExpiresAt  time.Time `json:"expires_at"`
			ServerTime time.Time `json:"server_time"`
		} `json:"hold"`
		SourceRemaining int32 `json:"source_remaining"`
	}
	if json.Unmarshal(body, &conv) != nil || conv.Hold.ID == uuid.Nil {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return
	}
	// A replay must be judged by the child's lifecycle status, not its timestamp: a
	// confirmed claim keeps its elapsed expires_at forever (a 409 here would instruct
	// staff to carve the same seats twice), finalizing is live regardless of deadline,
	// and a terminal expired/released child must not become a reservation no checkout
	// can complete — that capacity is already back in the public pool (ADR-023).
	if code == 200 {
		switch conv.Hold.Status {
		case "confirmed", "finalizing":
			// live or already sold — the replay is legitimate; persist/return below
		case "held":
			if !conv.Hold.ExpiresAt.After(conv.Hold.ServerTime) {
				write(w, 409, map[string]string{"error": "converted hold expired; place a new conversion"})
				return
			}
		case "expired", "released":
			// Terminal: that capacity is public again; a reservation here could never
			// check out, and re-carving is an explicit new staff operation.
			write(w, 409, map[string]string{"error": "converted hold is no longer usable; place a new conversion"})
			return
		default:
			// Empty or future status (version skew): unknown is not terminal — advising
			// a re-conversion here could double-carve a still-live child (ADR-017's
			// rule: never judge a future variant with today's semantics).
			write(w, 502, map[string]string{"error": "invalid inventory response"})
			return
		}
	}
	// The sale is at the price of the hold, not at the price that the catalog gave this attempt: a replay finds the hold
	// of the first attempt, and the catalog price can have changed since (ADR-023). Inventory omits a zero amount, so a
	// missing currency is what shows a hold without a price.
	unit, currency := conv.Hold.UnitAmount, conv.Hold.Currency
	if currency != "EUR" || unit < 0 || unit > math.MaxInt64/int64(in.Quantity) {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return
	}
	total := unit * int64(in.Quantity)
	// Namespaced so a staff key can never collide with a public reserve key — and the
	// two staff families can never collide with each other.
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(ns+in.OrganizerID.String()+":"+key))
	buyer := uuid.NewSHA1(uuid.NameSpaceOID, []byte("buyer:"+id.String()))
	// face_value_amount = total: the staff paths are deliberately fee-free (they
	// keep writing a NULL fee snapshot for the same reason they write a NULL
	// price snapshot), so the two numbers are equal by construction here.
	_, err = s.db.ExecContext(r.Context(), `INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$10,'held') ON CONFLICT(id) DO NOTHING`,
		id, in.OrganizerID, conv.Hold.ID, o.PerformanceID, in.TicketTypeID, buyer, in.Quantity, unit, total, currency)
	if err != nil {
		write(w, 500, map[string]string{"error": "persist reservation"})
		return
	}
	status := 201
	if code == 200 {
		status = 200
	}
	write(w, status, map[string]any{"reservation_id": id, "hold_id": conv.Hold.ID, "buyer_id": buyer, "amount": total, "currency": currency, "expires_at": conv.Hold.ExpiresAt, "server_time": conv.Hold.ServerTime, "source_remaining": conv.SourceRemaining})
}

func (s *Server) deliveryEmail(w http.ResponseWriter, r *http.Request) {
	if !httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.token) {
		write(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid buyer"})
		return
	}
	var email string
	if err := s.db.QueryRowContext(r.Context(), `SELECT email FROM buyer_pii WHERE buyer_id=$1`, id).Scan(&email); err != nil {
		code, message := persistenceReadProblem(err)
		write(w, code, map[string]string{"error": message})
		return
	}
	write(w, 200, map[string]string{"email": email})
}
func (s *Server) getOrder(w http.ResponseWriter, r *http.Request) {
	id, e := uuid.Parse(chi.URLParam(r, "id"))
	if e != nil {
		write(w, 400, map[string]string{"error": "invalid order id"})
		return
	}
	var status string
	// customer_id is deliberately NOT selected, not merely omitted from the
	// response: this read is public and answers for any order id, and order ids
	// are derived from the organizer plus the checkout idempotency key, so the
	// field told anyone who could recompute an id whether that order has an
	// account behind it (ai-review S3). Nothing consumed it. The endpoint's
	// remaining disclosure — status, for a guessed id — is TKT-222's, which
	// makes the whole read authenticated and ownership-scoped.
	e = s.db.QueryRowContext(r.Context(), `SELECT status FROM orders WHERE id=$1`, id).Scan(&status)
	if e != nil {
		code, message := persistenceReadProblem(e)
		if code != http.StatusNotFound {
			slog.Default().ErrorContext(r.Context(), "load order", "err", e)
		}
		write(w, code, map[string]string{"error": message})
		return
	}
	write(w, 200, map[string]any{"order_id": id, "status": status})
}
