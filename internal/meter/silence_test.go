package meter

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.bug.st/serial"
)

// These tests replay the 2026-12-06 fault. Under transmit RF the meter's
// USB-serial adapter logged "usb_serial_generic_read_bulk_callback - urb
// stopped: -32". The port stayed open, the 'P' polls still went out, and
// every read came back empty with no error, so the server polled a deaf
// port for 23 minutes without a word in the log. A fake port does the same.

const testFrame = ";1457.00,49.3,005.0,2,N8LP  ,0,2,61.6,1.02\r\n"

type fakeMeter struct {
	on      atomic.Bool // the meter answers polls
	failOps atomic.Int32
	mu      sync.Mutex
	ports   []*fakePort
	opens   []time.Time
}

func (m *fakeMeter) open(name string, mode *serial.Mode) (serial.Port, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opens = append(m.opens, time.Now())
	if m.failOps.Load() > 0 {
		m.failOps.Add(-1)
		return nil, errors.New("no such device")
	}
	p := &fakePort{meter: m, timeout: 30 * time.Millisecond}
	m.ports = append(m.ports, p)
	return p, nil
}

func (m *fakeMeter) port(i int) *fakePort {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i >= len(m.ports) {
		return nil
	}
	return m.ports[i]
}

func (m *fakeMeter) openTimes() []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]time.Time(nil), m.opens...)
}

type fakePort struct {
	meter   *fakeMeter
	timeout time.Duration
	deaf    atomic.Bool // this handle's reads stopped (the URB stall)
	gone    atomic.Bool // the adapter was unplugged: reads fail
	closed  atomic.Bool
	mu      sync.Mutex
	pending []byte
}

func (p *fakePort) Write(b []byte) (int, error) {
	if bytes.IndexByte(b, 'P') >= 0 && p.meter.on.Load() {
		p.mu.Lock()
		p.pending = append(p.pending, testFrame...)
		p.mu.Unlock()
	}
	return len(b), nil
}

func (p *fakePort) Read(b []byte) (int, error) {
	if p.gone.Load() {
		return 0, errors.New("device disconnected")
	}
	p.mu.Lock()
	if p.deaf.Load() {
		p.pending = nil
	}
	if len(p.pending) > 0 {
		n := copy(b, p.pending)
		p.pending = p.pending[n:]
		p.mu.Unlock()
		return n, nil
	}
	p.mu.Unlock()
	time.Sleep(p.timeout)
	return 0, nil // what a stalled read looks like: a timeout, no error
}

func (p *fakePort) SetReadTimeout(t time.Duration) error { p.timeout = t; return nil }
func (p *fakePort) Close() error                         { p.closed.Store(true); return nil }
func (p *fakePort) SetMode(*serial.Mode) error           { return nil }
func (p *fakePort) Drain() error                         { return nil }
func (p *fakePort) ResetInputBuffer() error              { return nil }
func (p *fakePort) ResetOutputBuffer() error             { return nil }
func (p *fakePort) SetDTR(bool) error                    { return nil }
func (p *fakePort) SetRTS(bool) error                    { return nil }
func (p *fakePort) Break(time.Duration) error            { return nil }
func (p *fakePort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return &serial.ModemStatusBits{}, nil
}

// syncBuf is a log sink the test can read while the owner writes to it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) count(level, msg string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, l := range strings.Split(s.b.String(), "\n") {
		if strings.Contains(l, "level="+level) && strings.Contains(l, msg) {
			n++
		}
	}
	return n
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// startOwner runs an Owner on the fake meter with short timings: polls
// every 20 ms, silence after 100 ms, doubling up to 400 ms.
func startOwner(t *testing.T, m *fakeMeter) (*Owner, *syncBuf) {
	t.Helper()
	logs := &syncBuf{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	o := NewOwner(SerialConfig{Port: "/dev/fake", Baud: 115200, PollInterval: 20 * time.Millisecond},
		make(chan Snapshot, 1), logger)
	o.open = m.open
	o.silenceAfter, o.silenceMax = 100*time.Millisecond, 400*time.Millisecond
	o.silenceLimit = o.silenceAfter
	o.retryFirst, o.retryMax = 50*time.Millisecond, 400*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { o.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return o, logs
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

func frameSince(o *Owner, t0 time.Time) bool {
	raw, at := o.LastFrame()
	return raw != nil && at.After(t0)
}

func TestDeafPortIsReopened(t *testing.T) {
	m := &fakeMeter{}
	m.on.Store(true)
	o, logs := startOwner(t, m)
	if !waitFor(t, time.Second, func() bool { return frameSince(o, time.Time{}) }) {
		t.Fatal("no frame from a healthy meter")
	}

	m.port(0).deaf.Store(true) // the read URB stops; the meter itself is fine
	stalled := time.Now()
	if !waitFor(t, time.Second, func() bool { return frameSince(o, stalled) }) {
		t.Fatalf("no fresh frame after the stall: %d opens\n%s", len(m.openTimes()), logs)
	}
	if !m.port(0).closed.Load() {
		t.Error("the deaf port was not closed")
	}
	if n := len(m.openTimes()); n != 2 {
		t.Errorf("opens = %d, want 2 (one reopen)", n)
	}
	// One line at the default level (error), so the journal shows it.
	if n := logs.count("ERROR", "no reply from the meter"); n != 1 {
		t.Errorf("%d ERROR lines for the stall, want 1\n%s", n, logs)
	}
	if n := logs.count("INFO", "meter replying again"); n != 1 {
		t.Errorf("%d recovery lines, want 1\n%s", n, logs)
	}
}

func TestSilentMeterBacksOffAndIsSeenAtOnce(t *testing.T) {
	m := &fakeMeter{} // switched off: silent, but nothing is wrong
	o, logs := startOwner(t, m)
	time.Sleep(1600 * time.Millisecond)
	// Limits 100, 200, 400, 400 ms: opens at about 0, 0.1, 0.3, 0.7, 1.1,
	// 1.5 s. Without the backoff it would be one every 100 ms (16).
	if n := len(m.openTimes()); n < 3 || n > 7 {
		t.Errorf("opens in 1.6 s = %d, want 3-7 (backoff)", n)
	}
	if n := logs.count("ERROR", "no reply from the meter"); n != 1 {
		t.Errorf("%d ERROR lines while silent, want 1 per silence\n%s", n, logs)
	}

	// The port stays open between checks, so a meter switched back on is
	// read at the next poll, not at the next reopen.
	m.on.Store(true)
	on := time.Now()
	if !waitFor(t, 150*time.Millisecond, func() bool { return frameSince(o, on) }) {
		t.Errorf("meter switched on was not read within 150 ms\n%s", logs)
	}
}

func TestRetryDelayResetsAfterTheMeterAnswered(t *testing.T) {
	m := &fakeMeter{}
	m.on.Store(true)
	m.failOps.Store(3) // adapter not there yet: retries after 50, 100, 200 ms
	o, logs := startOwner(t, m)
	if !waitFor(t, 2*time.Second, func() bool { return frameSince(o, time.Time{}) }) {
		t.Fatalf("never opened\n%s", logs)
	}

	m.port(0).gone.Store(true) // unplugged after a good session
	gone := time.Now()
	if !waitFor(t, time.Second, func() bool { return len(m.openTimes()) >= 5 }) {
		t.Fatalf("no retry after the read error\n%s", logs)
	}
	// The port worked, so the next retry starts from retryFirst (50 ms), not
	// from the 400 ms the startup failures had grown it to.
	if d := m.openTimes()[4].Sub(gone); d > 250*time.Millisecond {
		t.Errorf("retry %v after a good session, want about 50 ms", d.Round(time.Millisecond))
	}
}
