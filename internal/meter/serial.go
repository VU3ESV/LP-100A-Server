package meter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"go.bug.st/serial"
)

// Command is a single ASCII control byte the LP-100A accepts.
type Command byte

const (
	CmdAlarm  Command = 'A' // increment SWR alarm setpoint
	CmdMode   Command = 'M' // increment display mode
	CmdToggle Command = 'F' // toggle peak/avg/tune
)

// ParseCommand maps the wire-protocol action name to the meter byte.
func ParseCommand(action string) (Command, bool) {
	switch action {
	case "alarm_step":
		return CmdAlarm, true
	case "mode_step":
		return CmdMode, true
	case "peak_toggle":
		return CmdToggle, true
	}
	return 0, false
}

type SerialConfig struct {
	Port         string
	Baud         int
	PollInterval time.Duration
}

// Owner is the single goroutine that holds the serial port and arbitrates
// reads (poll responses) and writes (control commands) so they never collide.
type Owner struct {
	cfg      SerialConfig
	commands chan Command
	out      chan<- Snapshot
	logger   *slog.Logger
	last     atomic.Pointer[frame]

	// Set by NewOwner; tests shorten the timings and fake the port.
	open         func(name string, mode *serial.Mode) (serial.Port, error)
	silenceAfter time.Duration // reopen a port that gives no byte this long
	silenceMax   time.Duration // cap of the doubling while silence lasts
	retryFirst   time.Duration // wait after a real error (open or read)
	retryMax     time.Duration

	// Used only by the Run goroutine.
	silenceLimit time.Duration // silenceAfter, doubled while the meter stays silent
	silentLogged bool          // the current silence has been logged
}

// Silence recovery. Under transmit RF the meter's USB-serial adapter can
// stop its read URB (Linux "usb_serial_generic_read_bulk_callback - urb
// stopped: -32", 2026-12-06). The port stays open, the polls still go out,
// and every read just times out empty, with no error, so without a check
// the server polls a deaf port for ever. A port that gives no byte for
// silenceAfter is therefore closed and opened again at once, which starts
// the read again. A meter that is switched off is silent too, so the limit
// doubles while silence lasts, up to silenceMax. The port stays open in
// between, so a meter switched back on is read at the next poll.
const (
	defaultSilenceAfter = 2 * time.Second // 20 missed polls at 100 ms
	defaultSilenceMax   = 60 * time.Second
	defaultRetryFirst   = time.Second
	defaultRetryMax     = 30 * time.Second
)

// errSilent ends a session whose port went quiet; Run reopens at once.
var errSilent = errors.New("no reply from the meter")

// frame is one poll response exactly as the meter sent it, from its ';'
// through its terminator. Never mutated after it is stored.
type frame struct {
	raw []byte
	at  time.Time
}

// LastFrame returns the most recent poll response that parsed cleanly, byte
// for byte as the meter sent it, and when it arrived. raw is nil until the
// first good frame. Callers must not modify raw.
func (o *Owner) LastFrame() (raw []byte, at time.Time) {
	f := o.last.Load()
	if f == nil {
		return nil, time.Time{}
	}
	return f.raw, f.at
}

// storeFrame keeps line, from its last ';' on, as the frame LastFrame
// returns. Anything before that ';' is echo or noise the meter's own
// response never starts with.
func (o *Owner) storeFrame(line []byte) {
	i := bytes.LastIndexByte(line, ';')
	if i < 0 {
		return
	}
	raw := make([]byte, len(line)-i)
	copy(raw, line[i:])
	o.last.Store(&frame{raw: raw, at: time.Now()})
}

func NewOwner(cfg SerialConfig, out chan<- Snapshot, logger *slog.Logger) *Owner {
	return &Owner{
		cfg:          cfg,
		commands:     make(chan Command, 16),
		out:          out,
		logger:       logger,
		open:         serial.Open,
		silenceAfter: defaultSilenceAfter,
		silenceMax:   defaultSilenceMax,
		retryFirst:   defaultRetryFirst,
		retryMax:     defaultRetryMax,
		silenceLimit: defaultSilenceAfter,
	}
}

// Submit queues a command for the next interleave slot. Returns false if the
// queue is full so callers can NACK the requesting client.
func (o *Owner) Submit(c Command) bool {
	select {
	case o.commands <- c:
		return true
	default:
		return false
	}
}

// Run loops forever, opening the port and polling. A port that goes silent
// is reopened at once (see errSilent); after a real error it waits, with
// exponential backoff that starts over once the meter has answered again.
// Returns only when ctx is cancelled.
func (o *Owner) Run(ctx context.Context) {
	retry := o.retryFirst
	for {
		heard, err := o.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errSilent) {
			continue // runOnce logged it
		}
		if heard {
			retry = o.retryFirst
		}
		if err != nil {
			o.logger.Warn("serial loop ended", "err", err, "retry_in", retry)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(retry*2, o.retryMax)
	}
}

// noteHeard runs at the first byte from a freshly opened port.
func (o *Owner) noteHeard() {
	if o.silentLogged {
		o.logger.Info("meter replying again")
	}
	o.silentLogged = false
	o.silenceLimit = o.silenceAfter
}

// noteSilent runs when a port has given no byte for silenceLimit. It logs
// once per silence, at error level so the default level shows it.
func (o *Owner) noteSilent(port string, silent time.Duration) {
	if !o.silentLogged {
		o.silentLogged = true
		o.logger.Error("no reply from the meter; reopening the serial port in case "+
			"the USB read stalled (normal while the meter is off; it keeps retrying)",
			"port", port, "silent_for", silent.Round(100*time.Millisecond))
	} else {
		o.logger.Debug("meter still silent; reopening the serial port again",
			"port", port, "silent_for", silent.Round(100*time.Millisecond))
	}
	o.silenceLimit = min(o.silenceLimit*2, o.silenceMax)
}

// runOnce holds one open port until an error, a silence or ctx ends it.
// heard reports whether the meter sent any byte on this port.
func (o *Owner) runOnce(ctx context.Context) (heard bool, err error) {
	portName := o.cfg.Port
	if portName == "" || portName == "auto" {
		var err error
		portName, err = autoDetectPort()
		if err != nil {
			return false, fmt.Errorf("autodetect: %w", err)
		}
	}

	mode := &serial.Mode{
		BaudRate: o.cfg.Baud,
		DataBits: 8,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
	}
	port, err := o.open(portName, mode)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", portName, err)
	}
	defer port.Close()

	// 30 ms inter-byte timeout. The LP-100A response (~43 bytes at 115200 baud)
	// arrives in <5 ms; the first 30 ms of idle after the last byte signals
	// end-of-frame, mirroring the Node-RED reference's "newline":"50" config.
	const readTimeout = 30 * time.Millisecond
	if err := port.SetReadTimeout(readTimeout); err != nil {
		return false, fmt.Errorf("set read timeout: %w", err)
	}
	o.logger.Info("serial open", "port", portName, "baud", o.cfg.Baud)
	lastByte := time.Now() // silence counts from the open

	ticker := time.NewTicker(o.cfg.PollInterval)
	defer ticker.Stop()

	buf := make([]byte, 256)
	line := make([]byte, 0, 128)

	for {
		select {
		case <-ctx.Done():
			return heard, nil
		case <-ticker.C:
			if err := o.drainCommands(port); err != nil {
				return heard, err
			}
			// Single-byte 'P' poll, matching the Node-RED reference flow
			// that's known to work with this meter's firmware. Don't
			// "improve" this without testing on real hardware first.
			if _, err := port.Write([]byte{'P'}); err != nil {
				return heard, fmt.Errorf("write poll: %w", err)
			}
			line = line[:0]
			frameDeadline := time.Now().Add(o.cfg.PollInterval - 10*time.Millisecond)
			if min := time.Now().Add(60 * time.Millisecond); frameDeadline.Before(min) {
				frameDeadline = min
			}
			for {
				n, err := port.Read(buf)
				if err != nil {
					return heard, fmt.Errorf("read: %w", err)
				}
				if n > 0 {
					lastByte = time.Now()
					if !heard {
						heard = true
						o.noteHeard()
					}
				}
				if n == 0 {
					// Idle gap: end-of-frame if we have data, else still waiting.
					if len(line) > 0 || time.Now().After(frameDeadline) {
						break
					}
					continue
				}
				line = append(line, buf[:n]...)
				if i := indexByte(line, '\n'); i >= 0 {
					// Keep the terminator: LastFrame replays the frame
					// verbatim. Parse trims it.
					line = line[:i+1]
					break
				}
				if len(line) > 200 {
					line = line[:0]
					break
				}
			}
			if silent := time.Since(lastByte); silent >= o.silenceLimit {
				o.noteSilent(portName, silent)
				return heard, errSilent
			}
			if len(line) == 0 {
				continue
			}
			snap, err := Parse(string(line))
			if err != nil {
				o.logger.Debug("parse error", "err", err, "raw", string(line))
				continue
			}
			o.storeFrame(line)
			// Per-frame debug trace (visible only with -v). Useful for
			// correlating wire data against TX state when the meter's
			// readouts look stuck or wrong.
			o.logger.Debug("frame",
				"raw", string(line),
				"power_w", snap.PowerW,
				"dbm", snap.DBm,
				"swr", snap.SWR,
				"z", snap.ZOhm,
				"phase", snap.PhaseDeg,
				"range", snap.Range,
				"mode", snap.Mode)
			select {
			case o.out <- snap:
			case <-ctx.Done():
				return heard, nil
			default:
				// Hub is slow; drop this sample. Next poll will replace it.
			}
		}
	}
}

// drainCommands writes any queued single-byte control characters with a
// generous post-command delay so the meter can fully process each before
// the next byte arrives. 200ms is enough headroom for the LP-100A's mode
// cycle (including the Peak-to-Avg screen) to settle between bytes.
func (o *Owner) drainCommands(port serial.Port) error {
	const postCommandSettle = 200 * time.Millisecond
	for {
		select {
		case cmd := <-o.commands:
			if _, err := port.Write([]byte{byte(cmd)}); err != nil {
				return fmt.Errorf("write cmd %c: %w", byte(cmd), err)
			}
			o.logger.Debug("sent command", "cmd", string(byte(cmd)))
			time.Sleep(postCommandSettle)
		default:
			return nil
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, v := range b {
		if v == c {
			return i
		}
	}
	return -1
}

func autoDetectPort() (string, error) {
	// Prefer the udev-assigned symlink if present.
	for _, hint := range []string{"/dev/ttyUSB_LPM", "/dev/serial/by-id/lp100a"} {
		if _, err := os.Stat(hint); err == nil {
			return hint, nil
		}
	}
	ports, err := serial.GetPortsList()
	if err != nil {
		return "", err
	}
	if len(ports) == 0 {
		return "", errors.New("no serial ports found")
	}
	for _, p := range ports {
		lp := strings.ToLower(p)
		if strings.Contains(lp, "usb") || strings.Contains(lp, "usbserial") {
			return p, nil
		}
	}
	return ports[0], nil
}
