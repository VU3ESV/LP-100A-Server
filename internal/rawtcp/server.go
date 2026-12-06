// Package rawtcp serves the LP-100A's own serial protocol over raw TCP, so an
// application written for a directly attached meter can use this server
// instead. Point the application's TCP setting, or a virtual COM port driver
// in raw-TCP mode (not RFC 2217 / telnet), at the listen address.
//
// Client bytes never reach the serial port. A 'P' is answered from the serial
// owner's most recent frame; 'A', 'M' and 'F' go through the owner's command
// queue, the same path WebSocket commands take, so every client sees the
// resulting change. All other bytes are dropped.
package rawtcp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"lp100a-server/internal/meter"
)

// Meter is what the server needs from the serial owner (*meter.Owner).
type Meter interface {
	LastFrame() (raw []byte, at time.Time)
	Submit(meter.Command) bool
}

type Options struct {
	Listen       string
	MaxClients   int
	AllowControl bool
	// StaleAfter is the oldest a frame may be and still answer a poll. Past
	// it the meter counts as gone and polls go unanswered, as an unplugged
	// meter's would, so the client's own timeout fires instead of the client
	// showing a frozen reading.
	StaleAfter time.Duration
}

// writeTimeout bounds a reply to a client that has stopped reading.
const writeTimeout = 2 * time.Second

type Server struct {
	meter  Meter
	opts   Options
	slots  chan struct{} // one token per connected client
	logger *slog.Logger
}

func New(m Meter, opts Options, logger *slog.Logger) *Server {
	return &Server{
		meter:  m,
		opts:   opts,
		slots:  make(chan struct{}, opts.MaxClients),
		logger: logger,
	}
}

// ListenAndServe listens on opts.Listen and serves until ctx is cancelled,
// then returns nil. Any other return is an error.
func (s *Server) ListenAndServe(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.opts.Listen)
	if err != nil {
		return err
	}
	s.logger.Info("raw tcp listening", "addr", ln.Addr().String())
	return s.Serve(ctx, ln)
}

// Serve accepts connections on ln until ctx is cancelled. Before returning it
// closes ln and every connection, and waits for their goroutines to end.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel() // closes ln, and every connection through serveConn
	context.AfterFunc(ctx, func() { ln.Close() })

	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// Transient, e.g. out of file descriptors: back off, keep serving.
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			s.logger.Warn("raw tcp accept", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			continue
		}
		backoff = 0

		select {
		case s.slots <- struct{}{}:
		default:
			s.logger.Warn("raw tcp max clients reached, rejecting", "addr", conn.RemoteAddr().String())
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.slots }()
			s.serveConn(ctx, conn)
		}()
	}
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	addr := conn.RemoteAddr().String()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()

	s.logger.Info("raw tcp client connected", "addr", addr)
	defer s.logger.Info("raw tcp client disconnected", "addr", addr)

	buf := make([]byte, 64)
	for {
		n, err := conn.Read(buf)
		if n > 0 && !s.handle(conn, addr, buf[:n]) {
			return
		}
		if err != nil {
			return
		}
	}
}

// handle acts on one chunk of client bytes and reports whether the connection
// is still usable. Several 'P's in one chunk (a client catching up after a
// network stall) get a single reply: each would get the same frame, and a
// burst of identical frames can derail a parser expecting one per poll.
func (s *Server) handle(conn net.Conn, addr string, chunk []byte) bool {
	poll := false
	for _, b := range chunk {
		switch c := meter.Command(b); c {
		case 'P':
			poll = true
		case meter.CmdAlarm, meter.CmdMode, meter.CmdToggle:
			s.command(addr, c)
		}
	}
	if !poll {
		return true
	}
	raw, at := s.meter.LastFrame()
	if raw == nil || time.Since(at) > s.opts.StaleAfter {
		return true
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := conn.Write(raw); err != nil {
		s.logger.Debug("raw tcp write", "addr", addr, "err", err)
		return false
	}
	return true
}

func (s *Server) command(addr string, c meter.Command) {
	cmd := string(byte(c))
	if !s.opts.AllowControl {
		s.logger.Debug("raw tcp control disabled, dropping command", "addr", addr, "cmd", cmd)
		return
	}
	if !s.meter.Submit(c) {
		s.logger.Warn("raw tcp command queue full, dropping command", "addr", addr, "cmd", cmd)
		return
	}
	s.logger.Debug("raw tcp command", "addr", addr, "cmd", cmd)
}
