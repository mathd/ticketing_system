package emission

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

// fake is the publisher, the marker and the owed rows. It records each call in order.
type fake struct {
	mu           sync.Mutex
	calls        []string
	onCall       func()
	refuse       map[string]error // call -> error
	performances []store.OwedPerformance
	seatMaps     []store.SeatMap
	listErr      error
	lists        int
}

func (f *fake) call(name string, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	name += " " + id.String()[:8]
	f.calls = append(f.calls, name)
	if f.onCall != nil {
		f.onCall()
	}
	return f.refuse[name]
}

func (f *fake) PerformancePublished(_ context.Context, p store.Performance) error {
	return f.call("send publication", p.ID)
}
func (f *fake) PerformanceArchived(_ context.Context, p store.Performance) error {
	return f.call("send archive", p.ID)
}
func (f *fake) SlotClosed(_ context.Context, p store.Performance) error {
	return f.call("send closed", p.ID)
}
func (f *fake) SlotReopened(_ context.Context, p store.Performance) error {
	return f.call("send reopened", p.ID)
}
func (f *fake) SeatMapPublished(_ context.Context, m store.SeatMap) error {
	return f.call("send seat map", m.ID)
}
func (f *fake) MarkPerformanceEventEmitted(_ context.Context, id uuid.UUID) error {
	return f.call("mark publication", id)
}
func (f *fake) MarkPerformanceArchiveEmitted(_ context.Context, id uuid.UUID) error {
	return f.call("mark archive", id)
}
func (f *fake) MarkClosureEmitted(_ context.Context, id uuid.UUID, version int32) error {
	return f.call("mark closure v"+string('0'+version), id)
}
func (f *fake) MarkSeatMapEventEmitted(_ context.Context, id uuid.UUID) error {
	return f.call("mark seat map", id)
}

func after[T any](rows []T, id func(T) uuid.UUID, after uuid.UUID, limit int) []T {
	var out []T
	for _, row := range rows {
		if key := id(row); bytes.Compare(key[:], after[:]) > 0 && len(out) < limit {
			out = append(out, row)
		}
	}
	return out
}

func (f *fake) ListOwedPerformances(_ context.Context, _ time.Duration, from uuid.UUID, limit int) ([]store.OwedPerformance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	return after(f.performances, func(o store.OwedPerformance) uuid.UUID { return o.Performance.ID }, from, limit), f.listErr
}

func (f *fake) ListOwedSeatMaps(_ context.Context, _ time.Duration, from uuid.UUID, limit int) ([]store.SeatMap, error) {
	return after(f.seatMaps, func(m store.SeatMap) uuid.UUID { return m.ID }, from, limit), nil
}

func (f *fake) expect(t *testing.T, want ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls:\n %s\nwant:\n %s", strings.Join(f.calls, "\n "), strings.Join(want, "\n "))
	}
}

func logger() (*slog.Logger, *bytes.Buffer) {
	var out bytes.Buffer
	return slog.New(slog.NewTextHandler(&out, nil)), &out
}

// id makes ids whose first eight characters are n and whose order is the order of n.
func id(n int) uuid.UUID {
	return uuid.UUID{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 15: 1}
}

func slot(n int, closure string, version int32) store.Performance {
	return store.Performance{ID: id(n), Closure: store.Closure{Status: closure, Version: version}}
}

var errNATS = errors.New("nats down")

func TestPerformanceSendsOnlyWhatIsOwedInTheOrderOfTheSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		slot   store.Performance
		owed   store.OwedEvents
		refuse string
		want   []string
		failed Event
	}{
		"nothing":     {slot(1, "open", 0), store.OwedEvents{}, "", nil, ""},
		"publication": {slot(1, "open", 0), store.OwedEvents{Publication: true}, "", []string{"send publication 00000001", "mark publication 00000001"}, ""},
		"closed":      {slot(1, "closed", 3), store.OwedEvents{Closure: true}, "", []string{"send closed 00000001", "mark closure v3 00000001"}, ""},
		"reopened":    {slot(1, "open", 4), store.OwedEvents{Closure: true}, "", []string{"send reopened 00000001", "mark closure v4 00000001"}, ""},
		"archive":     {slot(1, "open", 0), store.OwedEvents{Archive: true}, "", []string{"send archive 00000001", "mark archive 00000001"}, ""},
		"all": {slot(1, "closed", 1), store.OwedEvents{Publication: true, Closure: true, Archive: true}, "", []string{
			"send publication 00000001", "mark publication 00000001", "send closed 00000001", "mark closure v1 00000001", "send archive 00000001", "mark archive 00000001"}, ""},
		"publication refused": {slot(1, "closed", 1), store.OwedEvents{Publication: true, Closure: true, Archive: true}, "send publication 00000001",
			[]string{"send publication 00000001"}, Publication},
		"closure refused": {slot(1, "closed", 1), store.OwedEvents{Publication: true, Closure: true, Archive: true}, "send closed 00000001",
			[]string{"send publication 00000001", "mark publication 00000001", "send closed 00000001"}, Closure},
		"archive refused": {slot(1, "open", 0), store.OwedEvents{Archive: true}, "send archive 00000001", []string{"send archive 00000001"}, Archive},
		// The stream has the event, so a failed marker does not stop the next event.
		"marker failed": {slot(1, "open", 0), store.OwedEvents{Publication: true, Archive: true}, "mark publication 00000001", []string{
			"send publication 00000001", "mark publication 00000001", "send archive 00000001", "mark archive 00000001"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{refuse: map[string]error{tc.refuse: errNATS}}
			log, out := logger()
			failed, err := New(f, f, log).Performance(t.Context(), tc.slot, tc.owed)
			f.expect(t, tc.want...)
			if failed != tc.failed || (err != nil) != (tc.failed != "") {
				t.Errorf("failed event = %q err=%v, want %q", failed, err, tc.failed)
			}
			wantLines := 0
			if tc.refuse != "" {
				wantLines = 1
			}
			if got := strings.Count(out.String(), "level=ERROR"); got != wantLines {
				t.Errorf("%d error log(s), want %d: %s", got, wantLines, out)
			}
			for _, part := range []string{"event=" + string(tc.failed), id(1).String(), "nats down"} {
				if tc.failed != "" && !strings.Contains(out.String(), part) {
					t.Errorf("the log does not contain %q: %s", part, out)
				}
			}
		})
	}
}

func TestSeatMapIsMarkedOnlyAfterTheStreamHasIt(t *testing.T) {
	f := &fake{refuse: map[string]error{"send seat map 00000001": errNATS}}
	log, out := logger()
	if err := New(f, f, log).SeatMap(t.Context(), store.SeatMap{ID: id(1)}); !errors.Is(err, errNATS) {
		t.Errorf("refused seat map = %v", err)
	}
	if err := New(f, f, log).SeatMap(t.Context(), store.SeatMap{ID: id(2)}); err != nil {
		t.Error(err)
	}
	f.expect(t, "send seat map 00000001", "send seat map 00000002", "mark seat map 00000002")
	if !strings.Contains(out.String(), id(1).String()) || strings.Contains(out.String(), id(2).String()) {
		t.Errorf("log: %s", out)
	}
}

// A row that always fails must not hide the rows after it, also when it is the last one of a page.
func TestPassTriesEachOwedRowOnce(t *testing.T) {
	f := &fake{refuse: map[string]error{}}
	var want []string
	const rows = 2*relayPage + 1
	for n := 1; n <= rows; n++ {
		f.performances = append(f.performances, store.OwedPerformance{Performance: slot(n, "open", 0), Owed: store.OwedEvents{Publication: true}})
		name := " " + id(n).String()[:8]
		want = append(want, "send publication"+name)
		if n == 1 || n == relayPage {
			f.refuse["send publication"+name] = errNATS
		} else {
			want = append(want, "mark publication"+name)
		}
	}
	f.seatMaps = []store.SeatMap{{ID: id(7)}}
	want = append(want, "send seat map 00000007", "mark seat map 00000007")
	log, out := logger()
	if sent := NewRelay(f, New(f, f, log), time.Hour, log).Pass(t.Context()); sent != rows-2+1 {
		t.Errorf("sent = %d, want %d", sent, rows-1)
	}
	f.expect(t, want...)
	if !strings.Contains(out.String(), "level=WARN") {
		t.Error("the relay repaired rows without a log")
	}
}

// Without this, a stop of the service tries each other row of the page with a dead context and logs an error for it.
func TestPassStopsInAPageWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := &fake{onCall: cancel}
	for n := 1; n <= 3; n++ {
		f.performances = append(f.performances, store.OwedPerformance{Performance: slot(n, "open", 0), Owed: store.OwedEvents{Publication: true}})
	}
	log, _ := logger()
	NewRelay(f, New(f, f, log), time.Hour, log).Pass(ctx)
	f.expect(t, "send publication 00000001", "mark publication 00000001")
}

func TestPassIsSilentWhenNothingIsOwed(t *testing.T) {
	f := &fake{}
	log, out := logger()
	if sent := NewRelay(f, New(f, f, log), time.Hour, log).Pass(t.Context()); sent != 0 || out.Len() != 0 {
		t.Errorf("sent=%d log=%s", sent, out)
	}
}

func TestPassLogsAListFailureAndStillTriesTheSeatMaps(t *testing.T) {
	f := &fake{listErr: errors.New("database down"), seatMaps: []store.SeatMap{{ID: id(1)}}}
	log, out := logger()
	NewRelay(f, New(f, f, log), time.Hour, log).Pass(t.Context())
	f.expect(t, "send seat map 00000001", "mark seat map 00000001")
	if !strings.Contains(out.String(), "database down") {
		t.Errorf("log: %s", out)
	}
}

func TestRunStartsAtOnceRepeatsAndStops(t *testing.T) {
	f := &fake{}
	log, _ := logger()
	passes := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.lists }
	wait := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); passes() < n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d passes, want %d", passes(), n)
			}
		}
	}
	start := func(interval time.Duration) (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); NewRelay(f, New(f, f, log), interval, log).Run(ctx) }()
		return func() { cancel(); <-done }
	}
	stop := start(time.Hour)
	wait(1)
	stop()
	stop = start(time.Millisecond)
	wait(4)
	stop()
	after := passes()
	time.Sleep(20 * time.Millisecond)
	if passes() != after {
		t.Error("the relay runs after its context ended")
	}
}
