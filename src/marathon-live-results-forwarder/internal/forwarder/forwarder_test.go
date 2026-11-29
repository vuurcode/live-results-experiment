package forwarder

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/settings"
)

var quick = Timing{
	Retry: 20 * time.Millisecond, Heartbeat: 50 * time.Millisecond, Backoff: 10 * time.Millisecond,
	Gather: 5 * time.Millisecond, Flush: 500 * time.Millisecond,
}

// world is a fake source and a fake web server that note what happens in order.
type world struct {
	t      *testing.T
	source net.Listener
	web    *httptest.Server

	mu       sync.Mutex
	events   []string
	batches  []batch
	instance string
	status   int // when set, the web server answers batches with it
	conns    chan net.Conn
}

func newWorld(t *testing.T) *world {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // a test
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, source: l, instance: "one", conns: make(chan net.Conn, 10)}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			w.note("source connected")
			go func() {
				_, _ = c.Read(make([]byte, 1)) // returns when the forwarder closes
				w.note("source closed")
			}()
			w.conns <- c
		}
	}()
	w.web = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.web.Close)
	return w
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer key" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Method == http.MethodGet {
		w.events = append(w.events, "checked")
	} else {
		if w.status != 0 {
			rw.WriteHeader(w.status)
			return
		}
		var b batch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			w.t.Error(err)
		}
		w.batches = append(w.batches, b)
		if b.End {
			w.events = append(w.events, "ended")
		}
	}
	_ = json.NewEncoder(rw).Encode(reply{CompetitionID: "marathon-1", Server: w.instance})
}

func (w *world) note(event string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, event)
}

func (w *world) setStatus(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = code
}

func (w *world) messages() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, b := range w.batches {
		out = append(out, b.Messages...)
	}
	return out
}

func (w *world) history() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.events)
}

func (w *world) settings() settings.Settings {
	host, port, _ := net.SplitHostPort(w.source.Addr().String())
	n, _ := strconv.Atoi(port)
	return settings.Settings{SourceHost: host, SourcePort: n, Server: w.web.URL, APIKey: "key", Instance: strings.Repeat("a", 32)}
}

func (w *world) accept() net.Conn {
	w.t.Helper()
	select {
	case c := <-w.conns:
		w.t.Cleanup(func() { _ = c.Close() })
		return c
	case <-time.After(2 * time.Second):
		w.t.Fatal("the forwarder did not connect to the source")
		return nil
	}
}

func say(t *testing.T, c net.Conn, text string) {
	t.Helper()
	if _, err := c.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never: " + what)
		}
	}
}

func connect(t *testing.T, w *world, f *Forwarder) net.Conn {
	t.Helper()
	if err := f.Connect(w.settings()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Disconnect)
	return w.accept()
}

func TestMessagesArePassedOnInOrder(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	say(t, c, "noise{ZZ,1,2,3}\r\n{D,1,11,123456,Competitor 1,Sponsor}\r\n{S,1,1,")
	say(t, c, "1,400,31000,31000,False,1,0}")
	want := []string{"{ZZ,1,2,3}", "{D,1,11,,Competitor 1,Sponsor}", "{S,1,1,1,400,31000,31000,False,1,0}"}
	eventually(t, "all messages", func() bool { return slices.Equal(w.messages(), want) })
	eventually(t, "the counts", func() bool { return f.Status().MessagesSent == 3 })
	s := f.Status()
	if s.Phase != Connected || s.Source != LinkUp || s.Server != LinkUp || s.MessagesReceived != 3 || s.BytesReceived == 0 || s.BytesSent == 0 || s.CompetitionID != "marathon-1" || s.LastSent == nil || s.Error != "" {
		t.Errorf("status = %+v", s)
	}
}

func TestConnectAndDisconnectInOrder(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	w.setStatus(http.StatusBadGateway) // so that the message is still waiting when disconnecting
	say(t, c, "{ZR}")
	eventually(t, "a retry", func() bool { return f.Status().Server == LinkRetrying })
	time.AfterFunc(50*time.Millisecond, func() { w.setStatus(0) })
	f.Disconnect()
	if got := w.history(); !slices.Equal(got, []string{"checked", "source connected", "source closed", "ended"}) {
		t.Errorf("history = %v", got)
	}
	if got := w.messages(); !slices.Equal(got, []string{"{ZR}"}) {
		t.Errorf("messages = %v", got)
	}
	if s := f.Status(); s.Phase != Disconnected || s.Source != LinkOff || s.Server != LinkOff || s.Error != "" {
		t.Errorf("status = %+v", s)
	}
	if err := f.Connect(w.settings()); err != nil {
		t.Errorf("connecting again: %v", err)
	}
	f.Disconnect()
}

func TestDisconnectGivesUpWhenTheServerStaysAway(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	w.setStatus(http.StatusBadGateway)
	say(t, c, "{ZR}")
	eventually(t, "a retry", func() bool { return f.Status().Server == LinkRetrying })
	f.Disconnect()
	if s := f.Status(); s.Phase != Disconnected || s.Error == "" || s.MessagesLost != 1 {
		t.Errorf("status = %+v", s)
	}
}

func TestTheLogHasTheProblemsAndNoMessages(t *testing.T) {
	var log syncBuffer
	w, f := newWorld(t), New(quick, slog.New(slog.NewTextHandler(&log, nil)))
	c := connect(t, w, f)
	w.setStatus(http.StatusBadGateway)
	say(t, c, "{D,1,11,123456,Competitor 1,Sponsor}")
	eventually(t, "a retry", func() bool { return f.Status().Server == LinkRetrying })
	time.Sleep(100 * time.Millisecond) // several tries
	w.setStatus(0)
	eventually(t, "delivery", func() bool { return f.Status().MessagesSent == 1 })
	f.Disconnect()
	got := log.String()
	for _, want := range []string{"Connected", "502", "Working again", "Disconnected"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in the log", want)
		}
	}
	if strings.Count(got, "answers 502") != 1 || strings.Contains(got, "Competitor") || strings.Contains(got, "123456") || strings.Contains(got, "Bearer") {
		t.Errorf("log = %s", got)
	}
}

func TestTooManyWaitingMessagesAreCountedAsLost(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	f.maxWaiting = 3
	c := connect(t, w, f)
	w.setStatus(http.StatusBadGateway)
	say(t, c, "{Z1}{Z2}{Z3}{Z4}")
	eventually(t, "the loss", func() bool { return f.Status().MessagesLost == 4 })
	w.setStatus(0)
	say(t, w.accept(), "{ZR}")
	eventually(t, "the new state", func() bool { return slices.Contains(w.messages(), "{ZR}") })
}

func TestTheSourceIsNotConnectedWithoutAServerThatTakesTheKey(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	s := w.settings()
	s.APIKey = "wrong"
	if err := f.Connect(s); err == nil {
		t.Fatal("connected")
	}
	if got := f.Status(); got.Phase != Disconnected || got.Error == "" {
		t.Errorf("status = %+v", got)
	}
	if got := w.history(); len(got) != 0 {
		t.Errorf("history = %v", got)
	}
}

func TestConnectFailsWithoutASource(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	s := w.settings()
	_ = w.source.Close()
	if err := f.Connect(s); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("err = %v", err)
	}
	if f.Status().Phase != Disconnected {
		t.Error("not disconnected")
	}
}

func TestARefusedKeyStopsTheForwarder(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	w.setStatus(http.StatusUnauthorized)
	say(t, c, "{ZR}")
	eventually(t, "disconnected", func() bool { return f.Status().Phase == Disconnected })
	if !strings.Contains(f.Status().Error, "API key") {
		t.Errorf("error = %q", f.Status().Error)
	}
}

func TestAForbiddenAnswerIsTriedAgain(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	w.setStatus(http.StatusForbidden)
	say(t, c, "{ZR}")
	eventually(t, "a retry", func() bool { return f.Status().Server == LinkRetrying })
	w.setStatus(0)
	eventually(t, "delivery", func() bool { return slices.Equal(w.messages(), []string{"{ZR}"}) })
	if s := f.Status(); s.Phase != Connected || s.MessagesLost != 0 {
		t.Errorf("status = %+v", s)
	}
}

func TestRefusedMessagesStayCounted(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	w.setStatus(http.StatusBadRequest)
	say(t, c, "{ZR}")
	eventually(t, "the loss", func() bool { return f.Status().MessagesLost == 1 })
	w.setStatus(0)
	say(t, c, "{ZP}")
	eventually(t, "the next", func() bool { return f.Status().MessagesSent == 1 })
	if s := f.Status(); s.MessagesLost != 1 {
		t.Errorf("status = %+v", s)
	}
}

func TestTheEndIsToldAfterAShortOutage(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	connect(t, w, f)
	eventually(t, "the first heartbeat", func() bool { return f.Status().LastSent != nil })
	w.setStatus(http.StatusBadGateway)
	time.AfterFunc(50*time.Millisecond, func() { w.setStatus(0) })
	f.Disconnect()
	if got := w.history(); !slices.Contains(got, "ended") || f.Status().Error != "" {
		t.Errorf("history = %v, error = %q", got, f.Status().Error)
	}
}

func TestTheSourceIsConnectedAgainWhenItGoes(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	say(t, c, "{ZP}")
	eventually(t, "the first", func() bool { return len(w.messages()) == 1 })
	_ = c.Close()
	say(t, w.accept(), "{ZR}")
	eventually(t, "the second", func() bool { return slices.Equal(w.messages(), []string{"{ZP}", "{ZR}"}) })
	w.mu.Lock()
	defer w.mu.Unlock()
	sessions := map[string]bool{}
	for _, b := range w.batches {
		sessions[b.Session] = true
	}
	if len(sessions) != 2 {
		t.Errorf("sessions = %v", sessions)
	}
}

func TestARestartedServerGetsTheFullStatusAgain(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	c := connect(t, w, f)
	say(t, c, "{ZP}")
	eventually(t, "the first", func() bool { return len(w.messages()) == 1 })
	w.mu.Lock()
	w.instance = "two"
	w.mu.Unlock()
	// the heartbeat finds out, and the source is connected again
	w.accept()
	eventually(t, "connected again", func() bool { return f.Status().Source == LinkUp })
}

func TestHeartbeats(t *testing.T) {
	w, f := newWorld(t), New(quick, nil)
	connect(t, w, f)
	eventually(t, "heartbeats", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.batches) >= 3 && len(w.batches[2].Messages) == 0 && w.batches[2].Session != ""
	})
}

func TestReaderSkipsWhatIsNoMessage(t *testing.T) {
	long := "{" + strings.Repeat("a", maxMessage) + "}"
	tooLong := 0
	r := newReader(strings.NewReader("x}{A}"+long+"{B,\xff}{cut{D}{C"), func(int) {}, func() { tooLong++ })
	var got []string
	for {
		m, err := r.next()
		if err != nil {
			break
		}
		got = append(got, m)
	}
	if !slices.Equal(got, []string{"{A}", "{B,?}", "{D}"}) {
		t.Errorf("messages = %q", got)
	}
	if tooLong != 1 {
		t.Errorf("too long = %d", tooLong)
	}
}

func TestStrip(t *testing.T) {
	for in, want := range map[string]string{
		"{D,1,11,123456,Competitor 1,Sponsor}": "{D,1,11,,Competitor 1,Sponsor}",
		"{D,1,11,123456}":                      "{D,1,11,}",
		"{S,1,1,1,400,1,1,False,1,0}":          "{S,1,1,1,400,1,1,False,1,0}",
		"{WI,1,a\r\nb}":                        "{WI,1,a  b}",
	} {
		if got := strip(in); got != want {
			t.Errorf("strip(%q) = %q, want %q", in, got, want)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(b)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
