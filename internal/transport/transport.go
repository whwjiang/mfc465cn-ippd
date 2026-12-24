package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	DefaultRawPort  = "9100"
	DefaultLPDPort  = "515"
	DefaultLPDQueue = "BINARY_P1"
)

var lpdJobSeq atomic.Uint32

// Sender sends raw Brother .prn byte streams to a printer.
type Sender interface {
	Send(ctx context.Context, data []byte, jobName string) (int64, error)
}

// RawTCP sends print jobs directly over JetDirect / AppSocket TCP port 9100.
type RawTCP struct {
	Address     string
	DialTimeout time.Duration
	IOTimeout   time.Duration
}

// NormalizeAddr adds defaultPort if hostPort does not already specify a port.
func NormalizeAddr(hostPort, defaultPort string) string {
	hostPort = strings.TrimSpace(hostPort)
	if hostPort == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(hostPort); err == nil {
		return hostPort
	}
	return net.JoinHostPort(hostPort, defaultPort)
}

func (r *RawTCP) dialTimeout() time.Duration {
	if r.DialTimeout > 0 {
		return r.DialTimeout
	}
	return 10 * time.Second
}

func (r *RawTCP) ioTimeout() time.Duration {
	if r.IOTimeout > 0 {
		return r.IOTimeout
	}
	return 5 * time.Minute
}

// SendStream dials the printer over raw TCP and streams bytes from src until EOF.
func (r *RawTCP) SendStream(ctx context.Context, src io.Reader) (int64, error) {
	addr := NormalizeAddr(r.Address, DefaultRawPort)
	if addr == "" {
		return 0, fmt.Errorf("printer address is empty")
	}
	dialer := &net.Dialer{
		Timeout:   r.dialTimeout(),
		KeepAlive: 15 * time.Second,
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("connect raw TCP %s: %w", addr, err)
	}
	defer conn.Close()

	// Cancel blocked writes promptly if ctx is cancelled.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(deadline)
	} else {
		_ = conn.SetWriteDeadline(time.Now().Add(r.ioTimeout()))
	}

	n, err := io.Copy(conn, src)
	if err != nil {
		return n, fmt.Errorf("write raw TCP %s: %w", addr, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	return n, nil
}

// Send writes a complete .prn byte buffer over raw TCP :9100.
func (r *RawTCP) Send(ctx context.Context, data []byte, _ string) (int64, error) {
	return r.SendStream(ctx, &byteSliceReader{b: data})
}

type byteSliceReader struct {
	b []byte
}

func (r *byteSliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// LPD sends print jobs using RFC 1179 Line Printer Daemon protocol on TCP port 515.
// Brother MFC-465CN supports queue name "BINARY_P1".
type LPD struct {
	Address     string
	Queue       string
	DialTimeout time.Duration
	IOTimeout   time.Duration
}

// Send transmits data as a single binary LPD print job to the configured queue.
func (l *LPD) Send(ctx context.Context, data []byte, jobName string) (int64, error) {
	addr := NormalizeAddr(l.Address, DefaultLPDPort)
	if addr == "" {
		return 0, fmt.Errorf("printer address is empty")
	}
	queue := l.Queue
	if queue == "" {
		queue = DefaultLPDQueue
	}
	dialTimeout := l.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	ioTimeout := l.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = 5 * time.Minute
	}

	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("connect LPD %s: %w", addr, err)
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	}

	expectAck := func(stage string) error {
		var ack [1]byte
		if _, err := io.ReadFull(conn, ack[:]); err != nil {
			return fmt.Errorf("LPD %s ack: %w", stage, err)
		}
		if ack[0] != 0x00 {
			return fmt.Errorf("LPD %s rejected (code %#02x)", stage, ack[0])
		}
		return nil
	}

	// 1. Receive a printer job: \x02<queue>\n
	if _, err := fmt.Fprintf(conn, "\x02%s\n", queue); err != nil {
		return 0, fmt.Errorf("LPD receive-job command: %w", err)
	}
	if err := expectAck("receive-job"); err != nil {
		return 0, err
	}

	host, _ := os.Hostname()
	host = sanitizeLPDToken(host, "localhost")
	user := sanitizeLPDToken(os.Getenv("USER"), "print")
	if jobName == "" {
		jobName = "document"
	}
	seq := (lpdJobSeq.Add(1) % 999) + 1
	cfName := fmt.Sprintf("cfA%03d%s", seq, host)
	dfName := fmt.Sprintf("dfA%03d%s", seq, host)

	controlFile := fmt.Sprintf("H%s\nP%s\nJ%s\nl%s\nU%s\nN%s\n",
		host, user, sanitizeLPDLine(jobName), dfName, dfName, sanitizeLPDLine(jobName))

	// 2. Receive control file: \x02<count> <name>\n <bytes> \x00
	if _, err := fmt.Fprintf(conn, "\x02%d %s\n", len(controlFile), cfName); err != nil {
		return 0, fmt.Errorf("LPD control header: %w", err)
	}
	if err := expectAck("control-header"); err != nil {
		return 0, err
	}
	if _, err := io.WriteString(conn, controlFile); err != nil {
		return 0, fmt.Errorf("LPD control body: %w", err)
	}
	if _, err := conn.Write([]byte{0x00}); err != nil {
		return 0, fmt.Errorf("LPD control terminator: %w", err)
	}
	if err := expectAck("control-body"); err != nil {
		return 0, err
	}

	// 3. Receive data file: \x03<count> <name>\n <bytes> \x00
	if _, err := fmt.Fprintf(conn, "\x03%d %s\n", len(data), dfName); err != nil {
		return 0, fmt.Errorf("LPD data header: %w", err)
	}
	if err := expectAck("data-header"); err != nil {
		return 0, err
	}
	n, err := io.Copy(conn, &byteSliceReader{b: data})
	if err != nil {
		return n, fmt.Errorf("LPD data body: %w", err)
	}
	if _, err := conn.Write([]byte{0x00}); err != nil {
		return n, fmt.Errorf("LPD data terminator: %w", err)
	}
	if err := expectAck("data-body"); err != nil {
		return n, err
	}
	return n, nil
}

func sanitizeLPDToken(s, fallback string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 31 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

func sanitizeLPDLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 99 {
		s = s[:99]
	}
	return s
}
