package raster

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Format identifies the incoming raster container format.
type Format int

const (
	FormatUnknown Format = iota
	FormatPWG            // image/pwg-raster ("RaS2" BE or "2SaR" LE)
	FormatURF            // image/urf ("UNIRAST\x00")
)

func (f Format) String() string {
	switch f {
	case FormatPWG:
		return "image/pwg-raster"
	case FormatURF:
		return "image/urf"
	default:
		return "unknown"
	}
}

// ColorSpace identifies the pixel color model of a raster page.
type ColorSpace int

const (
	ColorSpaceGray  ColorSpace = iota // 8-bit luminance (0=black, 255=white)
	ColorSpaceRGB                     // 24-bit sRGB / DeviceRGB
	ColorSpaceBlack                   // K ink density (0=white, 255=black)
	ColorSpaceCMYK                    // 32-bit CMYK (0=white, 255=ink)
)

// PageHeader holds normalized metadata for one decoded PWG Raster or Apple URF page.
type PageHeader struct {
	Format        Format
	PageNumber    int
	Width         int
	Height        int
	XResDPI       int
	YResDPI       int
	BitsPerColor  int
	BitsPerPixel  int
	BytesPerLine  int
	ColorSpace    ColorSpace
	PageSizePtW   int // 72 DPI width in points (0 if not provided)
	PageSizePtH   int // 72 DPI height in points (0 if not provided)
	MediaType     string
}

// IsColor reports whether the page carries color channels (RGB or CMYK).
func (h *PageHeader) IsColor() bool {
	return h.ColorSpace == ColorSpaceRGB || h.ColorSpace == ColorSpaceCMYK
}

// Reader streams pages and scanlines from a PWG Raster or Apple URF input stream.
type Reader struct {
	br     *bufio.Reader
	format Format
	order  binary.ByteOrder

	// URF file-level page count (0 means stream until EOF).
	urfDeclaredPages uint32
	pagesRead        int

	// Current page state.
	cur        *PageHeader
	rowIndex   int
	repeatLeft int
	rawLine    []byte
	pixelBytes int // PackBits repeat unit in bytes (1 for 1bpp/8bpp, 3 for 24bpp, etc.)
	whitePixel []byte
}

// NewReader inspects the stream header and returns a streaming PWG Raster or Apple URF Reader.
func NewReader(r io.Reader) (*Reader, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	magic, err := br.Peek(4)
	if err != nil {
		return nil, fmt.Errorf("read raster magic: %w", err)
	}

	switch string(magic) {
	case "RaS2":
		if _, err := br.Discard(4); err != nil {
			return nil, err
		}
		return &Reader{br: br, format: FormatPWG, order: binary.BigEndian}, nil
	case "2SaR":
		if _, err := br.Discard(4); err != nil {
			return nil, err
		}
		return &Reader{br: br, format: FormatPWG, order: binary.LittleEndian}, nil
	case "UNIR":
		var hdr [12]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, fmt.Errorf("read URF header: %w", err)
		}
		if !bytes.Equal(hdr[:8], []byte("UNIRAST\x00")) {
			return nil, fmt.Errorf("invalid URF magic: %x", hdr[:8])
		}
		return &Reader{
			br:               br,
			format:           FormatURF,
			order:            binary.BigEndian,
			urfDeclaredPages: binary.BigEndian.Uint32(hdr[8:12]),
		}, nil
	default:
		return nil, fmt.Errorf("unrecognized raster magic %x (expected RaS2, 2SaR, or UNIRAST)", magic)
	}
}

// Format returns the detected raster format.
func (r *Reader) Format() Format {
	return r.format
}

// NextPage advances to the next page and returns its header, or io.EOF when no pages remain.
// Any unread scanlines from the previous page are drained automatically.
func (r *Reader) NextPage() (*PageHeader, error) {
	if r.cur != nil {
		for r.rowIndex < r.cur.Height {
			if _, err := r.nextRawLine(); err != nil {
				return nil, fmt.Errorf("drain previous page: %w", err)
			}
		}
		r.cur = nil
	}

	if r.format == FormatURF && r.urfDeclaredPages > 0 && uint32(r.pagesRead) >= r.urfDeclaredPages {
		return nil, io.EOF
	}

	switch r.format {
	case FormatPWG:
		return r.readPWGPageHeader()
	case FormatURF:
		return r.readURFPageHeader()
	default:
		return nil, fmt.Errorf("invalid raster format")
	}
}

func (r *Reader) readPWGPageHeader() (*PageHeader, error) {
	var hdr [1796]byte
	n, err := io.ReadFull(r.br, hdr[:])
	if err == io.EOF && n == 0 {
		return nil, io.EOF
	}
	if err != nil {
		return nil, fmt.Errorf("read PWG page header: %w", err)
	}

	bo := r.order
	u32 := func(off int) int { return int(bo.Uint32(hdr[off : off+4])) }

	xRes := u32(276)
	yRes := u32(280)
	ptW := u32(352)
	ptH := u32(356)
	w := u32(372)
	h := u32(376)
	bpc := u32(384)
	bpp := u32(388)
	bpl := u32(392)
	csCode := u32(400)

	if w <= 0 || h <= 0 || bpl <= 0 {
		return nil, fmt.Errorf("invalid PWG dimensions w=%d h=%d bpl=%d", w, h, bpl)
	}

	var cs ColorSpace
	switch csCode {
	case 0, 18: // DeviceW, sGray
		cs = ColorSpaceGray
	case 1, 19, 20: // DeviceRGB, sRGB, AdobeRGB
		cs = ColorSpaceRGB
	case 3: // Black (K only, 0=white, 1/255=black)
		cs = ColorSpaceBlack
	case 6: // CMYK
		cs = ColorSpaceCMYK
	default:
		return nil, fmt.Errorf("unsupported PWG cupsColorSpace=%d", csCode)
	}

	if bpc != 1 && bpc != 8 && bpc != 16 {
		return nil, fmt.Errorf("unsupported PWG cupsBitsPerColor=%d", bpc)
	}

	r.pagesRead++
	ph := &PageHeader{
		Format:       FormatPWG,
		PageNumber:   r.pagesRead,
		Width:        w,
		Height:       h,
		XResDPI:      xRes,
		YResDPI:      yRes,
		BitsPerColor: bpc,
		BitsPerPixel: bpp,
		BytesPerLine: bpl,
		ColorSpace:   cs,
		PageSizePtW:  ptW,
		PageSizePtH:  ptH,
		MediaType:    cString(hdr[128:192]),
	}
	r.initPageState(ph)
	return ph, nil
}

func (r *Reader) readURFPageHeader() (*PageHeader, error) {
	var hdr [32]byte
	n, err := io.ReadFull(r.br, hdr[:])
	if err == io.EOF && n == 0 {
		return nil, io.EOF
	}
	if err != nil {
		return nil, fmt.Errorf("read URF page header: %w", err)
	}

	bpp := int(hdr[0])
	csCode := hdr[1]
	w := int(binary.BigEndian.Uint32(hdr[12:16]))
	h := int(binary.BigEndian.Uint32(hdr[16:20]))
	dpi := int(binary.BigEndian.Uint32(hdr[20:24]))

	if w <= 0 || h <= 0 || bpp <= 0 {
		return nil, fmt.Errorf("invalid URF dimensions w=%d h=%d bpp=%d", w, h, bpp)
	}

	var cs ColorSpace
	var bpc int
	switch csCode {
	case 0, 4: // sGray, DeviceW
		cs = ColorSpaceGray
		bpc = bpp
	case 1, 3, 5: // sRGB, AdobeRGB, DeviceRGB
		cs = ColorSpaceRGB
		bpc = bpp / 3
	case 6: // DeviceCMYK
		cs = ColorSpaceCMYK
		bpc = bpp / 4
	default:
		return nil, fmt.Errorf("unsupported URF colorSpace=%d", csCode)
	}
	if bpc != 8 && bpc != 16 {
		return nil, fmt.Errorf("unsupported URF bpp=%d (bpc=%d) for colorSpace=%d", bpp, bpc, csCode)
	}
	bpl := (w*bpp + 7) / 8

	ptW, ptH := 0, 0
	if dpi > 0 {
		ptW = (w*72 + dpi/2) / dpi
		ptH = (h*72 + dpi/2) / dpi
	}

	r.pagesRead++
	ph := &PageHeader{
		Format:       FormatURF,
		PageNumber:   r.pagesRead,
		Width:        w,
		Height:       h,
		XResDPI:      dpi,
		YResDPI:      dpi,
		BitsPerColor: bpc,
		BitsPerPixel: bpp,
		BytesPerLine: bpl,
		ColorSpace:   cs,
		PageSizePtW:  ptW,
		PageSizePtH:  ptH,
	}
	r.initPageState(ph)
	return ph, nil
}

func (r *Reader) initPageState(ph *PageHeader) {
	r.cur = ph
	r.rowIndex = 0
	r.repeatLeft = 0
	if cap(r.rawLine) < ph.BytesPerLine {
		r.rawLine = make([]byte, ph.BytesPerLine)
	} else {
		r.rawLine = r.rawLine[:ph.BytesPerLine]
	}

	pb := ph.BitsPerPixel / 8
	if pb < 1 {
		pb = 1 // 1bpp uses 1-byte PackBits units
	}
	r.pixelBytes = pb
	r.whitePixel = make([]byte, pb)
	if ph.ColorSpace == ColorSpaceGray || ph.ColorSpace == ColorSpaceRGB {
		for i := range r.whitePixel {
			r.whitePixel[i] = 0xFF
		}
	}
	// ColorSpaceBlack and ColorSpaceCMYK use 0x00 for white.
}

// nextRawLine decodes (or repeats) the next scanline in native pixel format into r.rawLine.
func (r *Reader) nextRawLine() ([]byte, error) {
	if r.cur == nil {
		return nil, fmt.Errorf("no active page; call NextPage first")
	}
	if r.rowIndex >= r.cur.Height {
		return nil, io.EOF
	}
	if r.repeatLeft > 0 {
		r.repeatLeft--
		r.rowIndex++
		return r.rawLine, nil
	}

	repByte, err := r.br.ReadByte()
	if err != nil {
		return nil, fmt.Errorf("read line repeat at row %d: %w", r.rowIndex, err)
	}

	bpl := r.cur.BytesPerLine
	pb := r.pixelBytes
	pos := 0
	var pxBuf [8]byte

	for pos < bpl {
		ctrl, err := r.br.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("read packbits ctrl at row %d byte %d: %w", r.rowIndex, pos, err)
		}
		if ctrl == 0x80 {
			// End-of-line white fill (standard in Apple URF).
			for pos+pb <= bpl {
				copy(r.rawLine[pos:pos+pb], r.whitePixel)
				pos += pb
			}
			for pos < bpl {
				r.rawLine[pos] = r.whitePixel[0]
				pos++
			}
			break
		} else if ctrl < 0x80 {
			// Repeat next pixel (ctrl + 1) times.
			count := int(ctrl) + 1
			if _, err := io.ReadFull(r.br, pxBuf[:pb]); err != nil {
				return nil, fmt.Errorf("read repeat pixel at row %d: %w", r.rowIndex, err)
			}
			for k := 0; k < count && pos < bpl; k++ {
				n := copy(r.rawLine[pos:bpl], pxBuf[:pb])
				pos += n
			}
		} else {
			// Literal run of (257 - ctrl) pixels (2..128 pixels).
			count := 257 - int(ctrl)
			need := count * pb
			if pos+need > bpl {
				// Clamp safely if encoder padded to pixel boundary, while consuming exact bytes.
				tmp := make([]byte, need)
				if _, err := io.ReadFull(r.br, tmp); err != nil {
					return nil, fmt.Errorf("read literal pixels at row %d: %w", r.rowIndex, err)
				}
				copy(r.rawLine[pos:bpl], tmp)
				pos = bpl
			} else {
				if _, err := io.ReadFull(r.br, r.rawLine[pos:pos+need]); err != nil {
					return nil, fmt.Errorf("read literal pixels at row %d: %w", r.rowIndex, err)
				}
				pos += need
			}
		}
	}

	r.repeatLeft = int(repByte)
	r.rowIndex++
	return r.rawLine, nil
}

// ReadRGBRow decodes the next scanline and converts it into 8-bit sRGB (3 * page.Width bytes).
func (r *Reader) ReadRGBRow(dst []byte) error {
	raw, err := r.nextRawLine()
	if err != nil {
		return err
	}
	ph := r.cur
	w := ph.Width
	if len(dst) < w*3 {
		return fmt.Errorf("dst RGB buffer too small: %d < %d", len(dst), w*3)
	}

	switch ph.ColorSpace {
	case ColorSpaceRGB:
		if ph.BitsPerColor == 8 {
			copy(dst[:w*3], raw[:w*3])
		} else { // 16-bit big-endian (or stream endian) per channel -> take high byte
			hiOff := 0
			if r.order == binary.LittleEndian {
				hiOff = 1
			}
			for x := 0; x < w; x++ {
				so := x * 6
				do := x * 3
				dst[do+0] = raw[so+0+hiOff]
				dst[do+1] = raw[so+2+hiOff]
				dst[do+2] = raw[so+4+hiOff]
			}
		}
	case ColorSpaceGray:
		if ph.BitsPerColor == 8 {
			for x := 0; x < w; x++ {
				v := raw[x]
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		} else if ph.BitsPerColor == 1 {
			for x := 0; x < w; x++ {
				bit := (raw[x>>3] >> uint(7-(x&7))) & 1
				var v uint8
				if bit != 0 {
					v = 255
				}
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		} else { // 16-bit
			hiOff := 0
			if r.order == binary.LittleEndian {
				hiOff = 1
			}
			for x := 0; x < w; x++ {
				v := raw[x*2+hiOff]
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		}
	case ColorSpaceBlack:
		if ph.BitsPerColor == 1 {
			for x := 0; x < w; x++ {
				bit := (raw[x>>3] >> uint(7-(x&7))) & 1
				v := uint8(255)
				if bit != 0 {
					v = 0
				}
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		} else if ph.BitsPerColor == 8 {
			for x := 0; x < w; x++ {
				v := 255 - raw[x]
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		} else { // 16-bit
			hiOff := 0
			if r.order == binary.LittleEndian {
				hiOff = 1
			}
			for x := 0; x < w; x++ {
				v := 255 - raw[x*2+hiOff]
				do := x * 3
				dst[do+0], dst[do+1], dst[do+2] = v, v, v
			}
		}
	case ColorSpaceCMYK:
		if ph.BitsPerColor == 8 {
			for x := 0; x < w; x++ {
				so := x * 4
				c, m, y, k := int(raw[so]), int(raw[so+1]), int(raw[so+2]), int(raw[so+3])
				invK := 255 - k
				do := x * 3
				dst[do+0] = uint8(((255 - c) * invK + 127) / 255)
				dst[do+1] = uint8(((255 - m) * invK + 127) / 255)
				dst[do+2] = uint8(((255 - y) * invK + 127) / 255)
			}
		} else { // 16-bit
			hiOff := 0
			if r.order == binary.LittleEndian {
				hiOff = 1
			}
			for x := 0; x < w; x++ {
				so := x * 8
				c, m, y, k := int(raw[so+hiOff]), int(raw[so+2+hiOff]), int(raw[so+4+hiOff]), int(raw[so+6+hiOff])
				invK := 255 - k
				do := x * 3
				dst[do+0] = uint8(((255 - c) * invK + 127) / 255)
				dst[do+1] = uint8(((255 - m) * invK + 127) / 255)
				dst[do+2] = uint8(((255 - y) * invK + 127) / 255)
			}
		}
	}
	return nil
}

func cString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		b = b[:idx]
	}
	return string(b)
}
