package rawtcp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"lp100a-server/internal/meter"
)

const testFrame = ";1457.00,49.3,005.0,2,N8LP  ,0,2,61.6,1.02\r\n"

type fakeMeter struct {
	mu        sync.Mutex
	raw       []byte
	at        time.Time
	cmds      []meter.Command
	queueFull bool
}

func (f *fakeMeter) LastFrame() ([]byte, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.raw, f.at
}

func (f *fakeMeter) Submit(c meter.Command) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queueFull {
		return false
	}
	f.cmds = append(f.cmds, c)
	return true
}

func (f *fakeMeter) submitted() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b []byte
	for _, c := range f.cmds {
		b = append(b, byte(c))
	}
	return string(b)
}

func freshMeter() *fakeMeter {
	return &fakeMeter{raw: []byte(testFrame), at: time.Now()}
}

func newServer(m Meter, opts Options) *Server {
	if opts.MaxClients == 0 {
		opts.MaxClients = 4
	}
	if opts.StaleAfter == 0 {
		opts.StaleAfter = time.Minute
	}
	return New(m, opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// reply feeds chunk to handle as one read and returns everything the server
// wrote back, and whether it kept the connection.
func reply(t *testing.T, s *Server, chunk string) (string, bool) {
	t.Helper()
	srv, cli := net.Pipe()
	defer cli.Close()
	kept := make(chan bool, 1)
	go func() {
		kept <- s.handle(srv, "pipe", []byte(chunk))
		srv.Close()
	}()
	got, err := io.ReadAll(cli)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(got), <-kept
}

func TestPollRepliesWithFrameVerbatim(t *testing.T) {
	// "P" is what the server itself sends; " P" is the Node-RED flow's form.
	for _, poll := range []string{"P", " P", "P\r\n"} {
		got, kept := reply(t, newServer(freshMeter(), Options{}), poll)
		if got != testFrame || !kept {
			t.Errorf("poll %q: got %q kept=%v, want %q kept=true", poll, got, kept, testFrame)
		}
	}
}

func TestBurstOfPollsGetsOneReply(t *testing.T) {
	got, _ := reply(t, newServer(freshMeter(), Options{}), "PPPP")
	if got != testFrame {
		t.Errorf("got %q, want one frame %q", got, testFrame)
	}
}

func TestPollUnansweredWithoutFreshFrame(t *testing.T) {
	cases := map[string]*fakeMeter{
		"no frame yet": {},
		"stale frame":  {raw: []byte(testFrame), at: time.Now().Add(-2 * time.Second)},
	}
	for name, m := range cases {
		got, kept := reply(t, newServer(m, Options{StaleAfter: time.Second}), "P")
		if got != "" || !kept {
			t.Errorf("%s: got %q kept=%v, want no reply and the connection kept", name, got, kept)
		}
	}
}

func TestControlBytesReachTheMeterQueue(t *testing.T) {
	m := freshMeter()
	got, _ := reply(t, newServer(m, Options{AllowControl: true}), "AxMp?F\r\n Q")
	if got != "" {
		t.Errorf("commands drew a reply %q, want none", got)
	}
	if s := m.submitted(); s != "AMF" {
		t.Errorf("submitted %q, want %q (anything but A, M, F dropped)", s, "AMF")
	}
}

func TestControlBytesDroppedWhenControlDisabled(t *testing.T) {
	m := freshMeter()
	got, kept := reply(t, newServer(m, Options{AllowControl: false}), "AMFP")
	if s := m.submitted(); s != "" {
		t.Errorf("submitted %q with control disabled, want nothing", s)
	}
	if got != testFrame || !kept {
		t.Errorf("poll alongside dropped commands: got %q kept=%v, want the frame", got, kept)
	}
}

func TestFullCommandQueueKeepsConnection(t *testing.T) {
	m := freshMeter()
	m.queueFull = true
	if _, kept := reply(t, newServer(m, Options{AllowControl: true}), "M"); !kept {
		t.Error("connection dropped on a full command queue, want it kept")
	}
}

// serve runs s on a loopback listener. stop cancels it and returns what
// Serve returned; it is idempotent and also runs when the test ends.
func serve(t *testing.T, s *Server) (addr string, stop func() error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- s.Serve(ctx, ln) }()
	stop = sync.OnceValue(func() error {
		cancel()
		select {
		case err := <-errc:
			return err
		case <-time.After(2 * time.Second):
			return errors.New("Serve did not return after cancel")
		}
	})
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	return ln.Addr().String(), stop
}

// poll sends 'P' on conn and reads one frame back. It returns an error (EOF
// or a reset) if the server closed the connection instead.
func poll(conn net.Conn) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("P")); err != nil {
		return "", err
	}
	buf := make([]byte, len(testFrame))
	_, err := io.ReadFull(conn, buf)
	return string(buf), err
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestMaxClientsRejectsThenFreesSlot(t *testing.T) {
	addr, _ := serve(t, newServer(freshMeter(), Options{MaxClients: 1}))

	first := dial(t, addr)
	if got, err := poll(first); err != nil || got != testFrame {
		t.Fatalf("first client: got %q, %v", got, err)
	}

	second := dial(t, addr)
	_ = second.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := second.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("second client over the limit: read err %v, want EOF", err)
	}

	first.Close()
	// The slot frees once the server notices the close; retry until it has.
	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := poll(dial(t, addr))
		if err == nil && got == testFrame {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot never freed after first client left: last %q, %v", got, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStopClosesClientsAndReturnsNil(t *testing.T) {
	addr, stop := serve(t, newServer(freshMeter(), Options{}))
	conn := dial(t, addr)
	if got, err := poll(conn); err != nil || got != testFrame {
		t.Fatalf("poll: got %q, %v", got, err)
	}

	if err := stop(); err != nil {
		t.Errorf("Serve returned %v after cancel, want nil", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if rest, err := io.ReadAll(conn); err != nil || len(rest) != 0 {
		t.Errorf("client after shutdown: read %q, %v; want a clean close", rest, err)
	}
}
