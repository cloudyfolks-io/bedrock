package forward

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type receiver struct {
	mu     sync.Mutex
	server *httptest.Server
	status int
	ids    []string
	tokens []string
	bodies []int
	last   string
	sizes  []int
	// maxBody is the largest body that is taken, 0 means any.
	maxBody int
	// slowAbove holds the answer to a batch of more events until the sender
	// gives up, 0 means never.
	slowAbove int
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{status: http.StatusOK}
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var list struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Items      []struct {
				AuditID string `json:"auditID"`
			} `json:"items"`
		}
		err := json.Unmarshal(raw, &list)
		r.mu.Lock()
		if r.slowAbove > 0 && len(list.Items) > r.slowAbove {
			r.mu.Unlock()
			<-req.Context().Done()
			return
		}
		defer r.mu.Unlock()
		if r.maxBody > 0 && len(raw) > r.maxBody {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil || list.APIVersion != "audit.k8s.io/v1" || list.Kind != "EventList" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.status/100 == 2 {
			for _, item := range list.Items {
				r.ids = append(r.ids, item.AuditID)
			}
			r.tokens = append(r.tokens, req.Header.Get("Authorization"))
			r.bodies = append(r.bodies, len(list.Items))
			r.sizes = append(r.sizes, len(raw))
			r.last = string(raw)
		}
		if r.status/100 == 3 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *receiver) answer(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

func (r *receiver) received() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ids)
}

func (r *receiver) ca() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.server.Certificate().Raw})
}

type log struct {
	dir    string
	state  string
	next   int
	rotate int
}

func newLog(t *testing.T) *log {
	t.Helper()
	return &log{dir: t.TempDir(), state: filepath.Join(t.TempDir(), "position.json")}
}

func event(n int) string {
	return fmt.Sprintf(`{"kind":"Event","apiVersion":"audit.k8s.io/v1","auditID":"id-%d","stage":"ResponseComplete"}`, n)
}

func (l *log) append(t *testing.T, text string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(l.dir, "audit.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// write appends count events and returns their auditIDs.
func (l *log) write(t *testing.T, count int) []string {
	t.Helper()
	var ids []string
	for range count {
		l.next++
		l.append(t, event(l.next)+"\n")
		ids = append(ids, fmt.Sprintf("id-%d", l.next))
	}
	return ids
}

// roll renames the log as the API server does and returns the new name.
func (l *log) roll(t *testing.T) string {
	t.Helper()
	l.rotate++
	name := filepath.Join(l.dir, fmt.Sprintf("audit-2026-01-01T00-00-%02d.000.log", l.rotate))
	if err := os.Rename(filepath.Join(l.dir, "audit.log"), name); err != nil {
		t.Fatal(err)
	}
	return name
}

func (l *log) forwarder(t *testing.T, r *receiver) *Forwarder {
	t.Helper()
	f, err := New(Config{Dir: l.dir, StateFile: l.state, URL: r.server.URL, CA: r.ca(), Objects: true, TokenFile: filepath.Join(l.dir, "..", "no-token")})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// drain steps until nothing moves and fails the test on an error.
func drain(t *testing.T, f *Forwarder) {
	t.Helper()
	for range 1000 {
		moved, err := f.step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !moved {
			return
		}
	}
	t.Fatal("the forwarder never came to rest")
}

func expect(t *testing.T, r *receiver, want []string) {
	t.Helper()
	if got := r.received(); !slices.Equal(got, want) {
		t.Fatalf("received %v, want %v", got, want)
	}
}

func TestSendsEveryEventAndThenOnlyTheNewOnes(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	want := l.write(t, 3)
	drain(t, f)
	want = append(want, l.write(t, 2)...)
	drain(t, f)
	expect(t, r, want)
}

func TestFollowsRotation(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	want := l.write(t, 2)
	drain(t, f)
	want = append(want, l.write(t, 2)...)
	l.roll(t)
	drain(t, f)
	want = append(want, l.write(t, 2)...)
	l.roll(t)
	want = append(want, l.write(t, 1)...)
	l.roll(t)
	want = append(want, l.write(t, 1)...)
	drain(t, f)
	expect(t, r, want)
}

func TestRestartsFromTheSavedPosition(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	want := l.write(t, 3)
	drain(t, l.forwarder(t, r))
	l.roll(t)
	want = append(want, l.write(t, 2)...)
	drain(t, l.forwarder(t, r))
	expect(t, r, want)
}

func TestKeepsThePositionUntilTheReceiverAccepts(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	want := l.write(t, 3)
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized, http.StatusFound, http.StatusMovedPermanently} {
		r.answer(status)
		if _, err := f.step(context.Background()); err == nil {
			t.Fatalf("status %d counts as delivered", status)
		}
	}
	if f.state.Offset != 0 {
		t.Fatalf("the position moved without a delivery: %+v", f.state)
	}
	r.answer(http.StatusAccepted)
	drain(t, l.forwarder(t, r))
	expect(t, r, want)
}

func TestRetriesUntilTheReceiverIsBack(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	f.poll, f.minBackoff, f.maxBackoff = time.Millisecond, time.Millisecond, 5*time.Millisecond
	want := l.write(t, 3)
	r.answer(http.StatusServiceUnavailable)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	time.Sleep(30 * time.Millisecond)
	r.answer(http.StatusOK)
	deadline := time.Now().Add(10 * time.Second)
	for len(r.received()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	expect(t, r, want)
}

func TestLeavesAnUnfinishedLineForLater(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	want := l.write(t, 1)
	whole := event(99)
	l.append(t, whole[:20])
	drain(t, f)
	expect(t, r, want)
	l.append(t, whole[20:]+"\n")
	drain(t, f)
	expect(t, r, append(want, "id-99"))
}

func TestSkipsALineThatIsNoEvent(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	want := l.write(t, 1)
	l.append(t, "{\"cut\n")
	want = append(want, l.write(t, 1)...)
	drain(t, f)
	expect(t, r, want)
}

func TestSendsInBatches(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	f.maxEvents = 4
	want := l.write(t, 10)
	drain(t, f)
	expect(t, r, want)
	if !slices.Equal(r.bodies, []int{4, 4, 2}) {
		t.Fatalf("batches %v", r.bodies)
	}
	f.maxBytes = 1
	r.bodies = nil
	l.write(t, 2)
	drain(t, f)
	if !slices.Equal(r.bodies, []int{1, 1}) {
		t.Fatalf("batches by size %v", r.bodies)
	}
}

func TestReportsFilesThatRotatedAwayUnsent(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	l.write(t, 1)
	drain(t, f)
	l.write(t, 1)
	gone := l.roll(t)
	want := []string{"id-1"}
	want = append(want, l.write(t, 2)...)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	drain(t, f)
	expect(t, r, want)
	if value(t, f, "bedrock_audit_forward_last_loss_timestamp_seconds") == 0 {
		t.Fatal("the loss is not reported")
	}
	if value(t, l.forwarder(t, r), "bedrock_audit_forward_last_loss_timestamp_seconds") == 0 {
		t.Fatal("a restart forgets the loss")
	}
}

func TestReportsFilesThatRotatedAwayBeforeTheFirstDelivery(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	r.answer(http.StatusUnauthorized)
	l.write(t, 3)
	_, _ = f.step(context.Background())
	gone := l.roll(t)
	want := l.write(t, 3)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	r.answer(http.StatusOK)
	f = l.forwarder(t, r)
	drain(t, f)
	expect(t, r, want)
	if value(t, f, "bedrock_audit_forward_last_loss_timestamp_seconds") == 0 {
		t.Fatal("the loss is not reported")
	}
}

// run lets the forwarder work until the receiver has the events.
func run(t *testing.T, f *Forwarder, r *receiver, want []string) {
	t.Helper()
	f.poll, f.minBackoff, f.maxBackoff = time.Millisecond, time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for len(r.received()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	expect(t, r, want)
}

func TestSendsSmallerBatchesToAReceiverThatRefusesTheirSize(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	r.maxBody = 2000
	run(t, l.forwarder(t, r), r, l.write(t, 200))
}

func TestSendsSmallerBatchesOverASlowLink(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	r.slowAbove = 10
	f := l.forwarder(t, r)
	f.client.Timeout = 200 * time.Millisecond
	run(t, f, r, l.write(t, 40))
}

func TestGoesBackToFullBatches(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	f.maxEvents = 8
	want := l.write(t, 8)
	r.maxBody = 300
	if _, err := f.step(context.Background()); err == nil {
		t.Fatal("accepted")
	}
	r.maxBody = 0
	want = append(want, l.write(t, 20)...)
	drain(t, f)
	expect(t, r, want)
	if !slices.Equal(r.bodies, []int{4, 8, 8, 8}) {
		t.Fatalf("batches %v", r.bodies)
	}
}

func TestSendsObjectsOnlyWhenAskedTo(t *testing.T) {
	line := `{"auditID":"a","verb":"create","requestObject":{"spec":{"userData":"secret"}},"responseObject":{"spec":{"userData":"secret"}}}` + "\n"
	for _, objects := range []bool{false, true} {
		l, r := newLog(t), newReceiver(t)
		f := l.forwarder(t, r)
		f.config.Objects = objects
		l.append(t, line+`{"auditID":"b","verb":"get"}`+"\n")
		drain(t, f)
		expect(t, r, []string{"a", "b"})
		if got := strings.Contains(r.last, "secret"); got != objects || !strings.Contains(r.last, `"verb":"create"`) {
			t.Fatalf("objects %v, sent %s", objects, r.last)
		}
		if got := value(t, f, "bedrock_audit_forward_trimmed_events_total"); got != 0 {
			t.Fatalf("trimmed %v: only a refusal of the receiver counts", got)
		}
	}
}

func TestSendsAnEventThatIsTooLargeWithoutItsObjects(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	r.maxBody = 1000
	f := l.forwarder(t, r)
	big := strings.Repeat("x", 2000)
	l.append(t, `{"auditID":"big","requestObject":{"a":"`+big+`"},"responseObject":{"a":"`+big+`"}}`+"\n")
	want := append([]string{"big"}, l.write(t, 1)...)
	run(t, f, r, want)
	if got := value(t, f, "bedrock_audit_forward_trimmed_events_total"); got != 1 {
		t.Fatalf("trimmed %v", got)
	}
}

func TestKeepsAnEventThatIsRefusedWithoutItsObjectsToo(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	r.maxBody = 10
	f := l.forwarder(t, r)
	l.append(t, `{"auditID":"big","requestObject":{}}`+"\n")
	for range 3 {
		if _, err := f.step(context.Background()); err == nil {
			t.Fatal("accepted")
		}
	}
	if f.state.Offset != 0 {
		t.Fatalf("the position moved past an event that nobody took: %+v", f.state)
	}
}

func TestBodyIsNotLargerThanTheLinesOfTheBatch(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	line := `{"auditID":"amp","requestURI":"` + strings.Repeat("&<>", 500) + `"}` + "\n"
	l.append(t, line+line)
	drain(t, f)
	if len(r.sizes) != 1 || r.sizes[0] > 2*len(line)+100 {
		t.Fatalf("bodies of %v bytes for lines of %d", r.sizes, len(line))
	}
}

func TestErrorsDoNotHoldTheURL(t *testing.T) {
	l := newLog(t)
	f, err := New(Config{Dir: l.dir, StateFile: l.state, URL: "https://127.0.0.1:1/collect?token=SECRET123"})
	if err != nil {
		t.Fatal(err)
	}
	l.write(t, 1)
	if _, err := f.step(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET123") {
		t.Fatalf("got %v", err)
	}
}

func TestLastSuccessStartsAtTheStartOfThePod(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	before := float64(time.Now().Unix())
	if got := value(t, l.forwarder(t, r), "bedrock_audit_forward_last_success_timestamp_seconds"); got < before {
		t.Fatalf("last success %v, started at %v", got, before)
	}
}

func TestPendingBytesCountWhatIsNotSent(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	l.write(t, 2)
	l.roll(t)
	l.write(t, 1)
	r.answer(http.StatusInternalServerError)
	_, _ = f.step(context.Background())
	if got, want := value(t, f, "bedrock_audit_forward_pending_bytes"), float64(3*len(event(1))+3); got != want {
		t.Fatalf("pending %v, want %v", got, want)
	}
	r.answer(http.StatusOK)
	drain(t, f)
	if got := value(t, f, "bedrock_audit_forward_pending_bytes"); got != 0 {
		t.Fatalf("pending %v after delivery", got)
	}
}

func TestSendsTheTokenAsBearerAndReadsItEachTime(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f := l.forwarder(t, r)
	token := filepath.Join(t.TempDir(), "token")
	f.config.TokenFile = token
	l.write(t, 1)
	drain(t, f)
	for _, content := range []string{"first\n", "second"} {
		if err := os.WriteFile(token, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		l.write(t, 1)
		drain(t, f)
	}
	if want := []string{"", "Bearer first", "Bearer second"}; !slices.Equal(r.tokens, want) {
		t.Fatalf("authorization headers %q, want %q", r.tokens, want)
	}
}

func TestRefusesAReceiverOfAnUnknownCA(t *testing.T) {
	l, r := newLog(t), newReceiver(t)
	f, err := New(Config{Dir: l.dir, StateFile: l.state, URL: r.server.URL})
	if err != nil {
		t.Fatal(err)
	}
	l.write(t, 1)
	if _, err := f.step(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("got %v", err)
	}
}

func TestNewRefusesPlainHTTP(t *testing.T) {
	if _, err := New(Config{Dir: t.TempDir(), StateFile: "x", URL: "http://receiver.example"}); err == nil {
		t.Fatal("accepted")
	}
}

func value(t *testing.T, f *Forwarder, name string) float64 {
	t.Helper()
	families, err := f.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == name {
			metric := family.GetMetric()[0]
			return metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
		}
	}
	t.Fatalf("no metric %s", name)
	return 0
}
