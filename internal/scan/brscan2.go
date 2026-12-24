package scan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultScanPort = "54921"

	// brscan2 color mode strings sent in M=<mode>.
	ModeColor = "CGRAY"  // 24-bit color (MFC-465CN model type 12 sends 3-packet Cr/Y/Cb per line)
	ModeGray  = "GRAY64" // 8-bit grayscale
	ModeText  = "TEXT"   // 1-bit monochrome text
)

// ErrNoMorePages is returned when a multi-page (ADF) scan has no remaining documents.
var ErrNoMorePages = errors.New("no more pages")

// Request specifies scan parameters for one scan session.
type Request struct {
	DPI        int    // Resolution in DPI (100, 150, 200, 300, 600)
	Mode       string // ModeColor, ModeGray, or ModeText
	Brightness int    // 0..100 (default 50)
	Contrast   int    // 0..100 (default 50)
	// Scan region in pixels at DPI (0 width/height defaults to full scanner area from ESC I).
	X, Y, Width, Height int
	ADF                 bool // true = feeder (allows multi-page), false = flatbed platen
}

// DeviceInfo holds parsed dimensions returned by the ESC I query command.
type DeviceInfo struct {
	XDPI       int
	YDPI       int
	MediaType  int
	WidthMM10  int // tenths of mm
	WidthPx    int
	HeightMM10 int // tenths of mm
	HeightPx   int
}

// Scanner is the interface used by the eSCL server to acquire pages from a device.
type Scanner interface {
	Scan(ctx context.Context, req Request) ([]image.Image, error)
}

// Brscan2Client implements Brother's brscan2 TCP port 54921 network scanner protocol
// verified against brscan2-0.2.5-1 (Model Type 12: MFC-465CN).
type Brscan2Client struct {
	Address     string
	DialTimeout time.Duration
	IOTimeout   time.Duration
	// ColorYCbCr enables Model Type 12 (MFC-465CN) Cr/Y/Cb -> RGB conversion for CGRAY mode.
	// Defaults to true when created via NewBrscan2Client.
	ColorYCbCr bool
}

// NewBrscan2Client creates a Brscan2Client configured for the Brother MFC-465CN.
func NewBrscan2Client(address string) *Brscan2Client {
	return &Brscan2Client{
		Address:     address,
		DialTimeout: 10 * time.Second,
		IOTimeout:   2 * time.Minute,
		ColorYCbCr:  true,
	}
}

func (c *Brscan2Client) normalizedAddr() string {
	addr := strings.TrimSpace(c.Address)
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, DefaultScanPort)
}

// Scan connects to the MFC-465CN over TCP 54921, queries scan geometry via ESC I,
// starts scanning via ESC X, and decodes one page (platen) or all loaded pages (ADF).
func (c *Brscan2Client) Scan(ctx context.Context, req Request) ([]image.Image, error) {
	addr := c.normalizedAddr()
	if addr == "" {
		return nil, fmt.Errorf("scanner address is empty")
	}
	if req.DPI <= 0 {
		req.DPI = 200
	}
	if req.Mode == "" {
		req.Mode = ModeColor
	}
	if req.Brightness <= 0 {
		req.Brightness = 50
	}
	if req.Contrast <= 0 {
		req.Contrast = 50
	}

	dialTimeout := c.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	ioTimeout := c.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = 2 * time.Minute
	}

	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect scanner %s: %w", addr, err)
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_, _ = conn.Write([]byte{0x1B, 'R'}) // Best-effort cancel
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	}

	br := bufio.NewReaderSize(conn, 64*1024)

	// 1. Read initial status banner (e.g., "+OK 200 : Ready to use\r\n").
	banner, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read scanner banner: %w", err)
	}
	banner = strings.TrimSpace(banner)
	if !strings.HasPrefix(banner, "+OK") {
		return nil, fmt.Errorf("scanner not ready: %s", banner)
	}

	// 2. Query scanner capabilities/dimensions via ESC I.
	info, err := queryScannerInfo(conn, br, req.DPI, req.Mode)
	if err != nil {
		return nil, fmt.Errorf("query scanner info: %w", err)
	}

	// Clamp requested scan region to device limits.
	x0, y0, w, h := req.X, req.Y, req.Width, req.Height
	if w <= 0 || w > info.WidthPx {
		w = info.WidthPx
	}
	if h <= 0 || h > info.HeightPx {
		h = info.HeightPx
	}
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x0+w > info.WidthPx {
		w = info.WidthPx - x0
	}
	if y0+h > info.HeightPx {
		h = info.HeightPx - y0
	}
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid scan region (%d,%d,%d,%d) for device %dx%d", x0, y0, w, h, info.WidthPx, info.HeightPx)
	}

	// 3. Send ESC X scan-start command.
	// Model type 12 (MFC-465CN) uses C=NONE for CGRAY YCbCr and C=RLENGTH for GRAY64/TEXT.
	comp := "RLENGTH"
	if req.Mode == ModeColor && c.ColorYCbCr {
		comp = "NONE"
	}
	startCmd := fmt.Sprintf("\x1bX\nR=%d,%d\nM=%s\nC=%s\nB=%d\nN=%d\nU=OFF\nP=OFF\nA=%d,%d,%d,%d\n\x80",
		req.DPI, req.DPI, req.Mode, comp, req.Brightness, req.Contrast, x0, y0, w, h)
	if _, err := io.WriteString(conn, startCmd); err != nil {
		return nil, fmt.Errorf("send ESC X start command: %w", err)
	}

	var pages []image.Image
	for pageNum := 1; ; pageNum++ {
		img, more, err := readBrscan2Page(br, w, h, req.Mode, c.ColorYCbCr)
		if err != nil {
			if errors.Is(err, ErrNoMorePages) && len(pages) > 0 {
				break
			}
			return pages, fmt.Errorf("scan page %d: %w", pageNum, err)
		}
		if img != nil {
			pages = append(pages, img)
		}
		if !req.ADF || !more {
			break
		}
		// Request next ADF page via short ESC X command.
		if _, err := conn.Write([]byte{0x1B, 'X', '\n', 0x80}); err != nil {
			break
		}
	}

	// Clean session end.
	_, _ = conn.Write([]byte{0x1B, 'Q', '\n', 0x80})
	return pages, nil
}

func queryScannerInfo(w io.Writer, br *bufio.Reader, dpi int, mode string) (*DeviceInfo, error) {
	cmd := fmt.Sprintf("\x1bI\nR=%d,%d\nM=%s\n\x80", dpi, dpi, mode)
	if _, err := io.WriteString(w, cmd); err != nil {
		return nil, err
	}

	// Response format: 2-byte header (status, len) followed by ASCII CSV payload
	// "<xDPI>,<yDPI>,<mediaType>,<mmWidth>,<pxWidth>,<mmHeight>,<pxHeight>" (ending with 0x00 or \n).
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, fmt.Errorf("read ESC I header: %w", err)
	}
	payloadLen := int(hdr[1])
	var raw []byte
	if payloadLen > 0 {
		raw = make([]byte, payloadLen)
		if _, err := io.ReadFull(br, raw); err != nil {
			return nil, fmt.Errorf("read ESC I body (%d bytes): %w", payloadLen, err)
		}
	} else {
		// Fallback: read line if length byte was 0.
		line, err := br.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		raw = line
	}

	s := strings.TrimRight(string(bytes.TrimRight(raw, "\x00")), "\r\n\x80 ")
	fields := strings.Split(s, ",")
	if len(fields) < 7 {
		return nil, fmt.Errorf("unexpected ESC I response %q", s)
	}
	vals := make([]int, 7)
	for i := 0; i < 7; i++ {
		v, err := strconv.Atoi(strings.TrimSpace(fields[i]))
		if err != nil {
			return nil, fmt.Errorf("parse ESC I field %d (%q): %w", i, fields[i], err)
		}
		vals[i] = v
	}
	return &DeviceInfo{
		XDPI:       vals[0],
		YDPI:       vals[1],
		MediaType:  vals[2],
		WidthMM10:  vals[3],
		WidthPx:    vals[4],
		HeightMM10: vals[5],
		HeightPx:   vals[6],
	}, nil
}

// readBrscan2Page reads framed scan packets until a status marker (>= 0x80) terminates the page.
// Returns (image, hasMorePages, err).
func readBrscan2Page(br *bufio.Reader, expectedW, expectedH int, mode string, colorYCbCr bool) (image.Image, bool, error) {
	var packets [][]byte
	var status byte

	for {
		b, err := br.ReadByte()
		if err != nil {
			return nil, false, fmt.Errorf("read packet header: %w", err)
		}
		if b == 0x00 {
			// Keepalive / padding byte.
			continue
		}
		if b&0x80 != 0 {
			status = b
			break
		}

		// Data packet: uint16 LE length + payload bytes.
		var lenBuf [2]byte
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return nil, false, fmt.Errorf("read packet length (hdr=%#02x): %w", b, err)
		}
		plen := int(binary.LittleEndian.Uint16(lenBuf[:]))
		payload := make([]byte, plen)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, false, fmt.Errorf("read packet body (%d bytes, hdr=%#02x): %w", plen, b, err)
		}

		// Bit 1 (0x02) indicates TIFF PackBits (RLENGTH) compression.
		if b&0x02 != 0 {
			payload = DecompressPackBits(payload, expectedW)
		}
		packets = append(packets, payload)
	}

	switch status {
	case 0x80: // Page complete, more pages may follow (ADF).
		return assembleImage(packets, expectedW, expectedH, mode, colorYCbCr), true, nil
	case 0x81: // Page complete, end of document.
		if len(packets) == 0 {
			return nil, false, ErrNoMorePages
		}
		return assembleImage(packets, expectedW, expectedH, mode, colorYCbCr), false, nil
	case 0x84:
		return nil, false, fmt.Errorf("scan canceled by device (0x84)")
	case 0x85:
		return nil, false, ErrNoMorePages
	default:
		if len(packets) > 0 {
			return assembleImage(packets, expectedW, expectedH, mode, colorYCbCr), false, nil
		}
		return nil, false, fmt.Errorf("scanner returned error status %#02x", status)
	}
}

// DecompressPackBits decodes Brother brscan2 RLENGTH (standard TIFF PackBits) scanlines:
//   - b < 0x80: literal copy of (b + 1) bytes
//   - b == 0x80: no-op
//   - b > 0x80: repeat next byte (257 - b) times
func DecompressPackBits(src []byte, hintLen int) []byte {
	out := make([]byte, 0, hintLen)
	i := 0
	n := len(src)
	for i < n {
		b := src[i]
		i++
		if b < 0x80 {
			cnt := int(b) + 1
			if i+cnt > n {
				cnt = n - i
			}
			out = append(out, src[i:i+cnt]...)
			i += cnt
		} else if b == 0x80 {
			continue
		} else {
			if i >= n {
				break
			}
			rep := 257 - int(b)
			val := src[i]
			i++
			for r := 0; r < rep; r++ {
				out = append(out, val)
			}
		}
	}
	return out
}

func assembleImage(packets [][]byte, expectedW, expectedH int, mode string, colorYCbCr bool) image.Image {
	if len(packets) == 0 {
		return nil
	}

	switch mode {
	case ModeColor:
		rows := len(packets) / 3
		if rows == 0 {
			return nil
		}
		w := expectedW
		if len(packets[0]) > 0 && len(packets[0]) < w {
			w = len(packets[0])
		}
		img := image.NewRGBA(image.Rect(0, 0, w, rows))
		for y := 0; y < rows; y++ {
			p0 := packets[y*3+0]
			p1 := packets[y*3+1]
			p2 := packets[y*3+2]
			lineW := min(w, min(len(p0), min(len(p1), len(p2))))
			for x := 0; x < lineW; x++ {
				var r, g, b uint8
				if colorYCbCr {
					// Verified Model Type 12 (MFC-465CN) channel order: p0=Cr, p1=Y, p2=Cb.
					cr := float64(int(p0[x]) - 128)
					yv := float64(p1[x])
					cb := float64(int(p2[x]) - 128)
					r = clampByte(yv + 1.402*cr)
					g = clampByte(yv - 0.34414*cb - 0.71414*cr)
					b = clampByte(yv + 1.772*cb)
				} else {
					r, g, b = p0[x], p1[x], p2[x]
				}
				img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
			}
		}
		return img

	case ModeText:
		rows := len(packets)
		w := expectedW
		if len(packets[0])*8 < w {
			w = len(packets[0]) * 8
		}
		img := image.NewGray(image.Rect(0, 0, w, rows))
		for y := 0; y < rows; y++ {
			row := packets[y]
			for x := 0; x < w; x++ {
				bit := (row[x>>3] >> uint(7-(x&7))) & 1
				if bit != 0 {
					img.SetGray(x, y, color.Gray{Y: 0})
				} else {
					img.SetGray(x, y, color.Gray{Y: 255})
				}
			}
		}
		return img

	default: // ModeGray (GRAY64, 8-bit grayscale)
		rows := len(packets)
		w := expectedW
		if len(packets[0]) > 0 && len(packets[0]) < w {
			w = len(packets[0])
		}
		img := image.NewGray(image.Rect(0, 0, w, rows))
		for y := 0; y < rows; y++ {
			row := packets[y]
			lineW := min(w, len(row))
			copy(img.Pix[y*img.Stride:y*img.Stride+lineW], row[:lineW])
		}
		return img
	}
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}
