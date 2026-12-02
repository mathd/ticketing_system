package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TKT-632 (A3): the gateway gives a bodyless write a non-replayable empty body.
// Go's HTTP/1 transport frames it as Transfer-Encoding: chunked with a
// zero-length body. The request below has the same shape as the gateway's
// outbound request. It crosses a real socket into the contract-validated
// Catalog router, and reopen must have its normal outcome, not a 400.
func TestReopenAcceptsTheGatewayEmptyChunkedWrite(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	reason := "storm"
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", SlotCloseRequest{Reason: &reason}); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body.String())
	}

	framings := make(chan []string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case framings <- slices.Clone(r.TransferEncoding):
		default:
		}
		e.handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// The gateway's outbound shape: ContentLength 0, a non-nil body that is not
	// http.NoBody, and no GetBody.
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/performances/"+perfID.String()+"/reopen", io.NopCloser(http.NoBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(staffWriteHeader, testStaffWriteToken)
	req.Header.Set(organizerAssertionHeader, e.assertionFor(e.organizer))
	req.Header.Set("Idempotency-Key", "test-"+uuid.NewString())
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Without this, a request sent with Content-Length: 0 would pass for the
	// wrong reason.
	var framing []string
	select {
	case framing = <-framings:
	default:
		t.Fatal("the router received no request")
	}
	if !slices.Equal(framing, []string{"chunked"}) {
		t.Fatalf("the router received Transfer-Encoding %q, want [chunked]", framing)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reopen with an empty chunked body: %d %s", resp.StatusCode, body)
	}
	var p Performance
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode Performance: %v (body: %s)", err, body)
	}
	if p.Closure.Status != "open" || p.Closure.ClosedAt != nil {
		t.Fatalf("reopen not applied: %+v", p.Closure)
	}
	if len(e.pub.reopened) != 1 {
		t.Fatalf("reopen must emit once, got %d", len(e.pub.reopened))
	}
}
