package brother

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"image"
	"io"
)

// JobOptions configures a Brother MFC-465CN Plain Paper / Normal print job.
type JobOptions struct {
	Paper PaperSpec // PaperLetter or PaperA4
	Color bool      // false = Mono (2bpp K), true = Color (2bpp CMYK)
	BiDir bool      // true = Bi-directional ON (default), false = OFF
}

// DefaultJobOptions returns Plain Paper / Normal / Color / US Letter / BiDir ON.
func DefaultJobOptions() JobOptions {
	return JobOptions{
		Paper: PaperLetter,
		Color: true,
		BiDir: true,
	}
}

// JobEncoder streams one or more pages to an io.Writer in Brother MFC-465CN wire format.
type JobEncoder struct {
	w          *bufio.Writer
	started    bool
	closed     bool
	pagesCount int
}

// NewJobEncoder creates a new streaming job encoder writing to dst.
func NewJobEncoder(dst io.Writer) *JobEncoder {
	return &JobEncoder{
		w: bufio.NewWriterSize(dst, 64*1024),
	}
}

func (j *JobEncoder) ensureJobPreamble() error {
	if j.started {
		return nil
	}
	zeros := make([]byte, PreambleNullBytes)
	if _, err := j.w.Write(zeros); err != nil {
		return err
	}
	if _, err := j.w.Write(EscEnterIJ); err != nil {
		return err
	}
	if _, err := j.w.Write(EscReset); err != nil {
		return err
	}
	j.started = true
	return nil
}

// StartPage begins encoding a new page with the given options and returns a streaming PageEncoder.
// Callers feed scanlines via WriteRGBRow / WriteGrayRow and finalize with PageEncoder.Close().
func (j *JobEncoder) StartPage(opts JobOptions) (*PageEncoder, error) {
	if j.closed {
		return nil, fmt.Errorf("job encoder is already closed")
	}
	if opts.Paper.Width <= 0 || opts.Paper.Height <= 0 {
		opts.Paper = PaperLetter
	}
	if err := j.ensureJobPreamble(); err != nil {
		return nil, err
	}
	if err := writePageHeader(j.w, opts); err != nil {
		return nil, err
	}
	j.pagesCount++
	return newPageEncoder(j.w, opts), nil
}

// EncodeImage is a convenience helper that encodes an entire Go image.Image as one page.
// The image is placed at (0, 0) on a white canvas of opts.Paper.Width x opts.Paper.Height
// (or cropped if larger).
func (j *JobEncoder) EncodeImage(opts JobOptions, img image.Image) error {
	pe, err := j.StartPage(opts)
	if err != nil {
		return err
	}
	b := img.Bounds()
	imgW := b.Dx()
	imgH := b.Dy()
	w := opts.Paper.Width
	h := opts.Paper.Height

	rgbRow := make([]byte, w*3)
	for y := 0; y < h; y++ {
		if y < imgH {
			// Fill row from image, padding right edge with white.
			copyW := imgW
			if copyW > w {
				copyW = w
			}
			switch src := img.(type) {
			case *image.RGBA:
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				for x := 0; x < copyW; x++ {
					so := off + x*4
					do := x * 3
					a := uint32(src.Pix[so+3])
					if a == 255 {
						rgbRow[do+0] = src.Pix[so+0]
						rgbRow[do+1] = src.Pix[so+1]
						rgbRow[do+2] = src.Pix[so+2]
					} else if a == 0 {
						rgbRow[do+0] = 255
						rgbRow[do+1] = 255
						rgbRow[do+2] = 255
					} else {
						// Alpha-composite over white paper.
						inv := 255 - a
						rgbRow[do+0] = uint8((uint32(src.Pix[so+0])*a + 255*inv + 127) / 255)
						rgbRow[do+1] = uint8((uint32(src.Pix[so+1])*a + 255*inv + 127) / 255)
						rgbRow[do+2] = uint8((uint32(src.Pix[so+2])*a + 255*inv + 127) / 255)
					}
				}
			case *image.NRGBA:
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				for x := 0; x < copyW; x++ {
					so := off + x*4
					do := x * 3
					a := uint32(src.Pix[so+3])
					if a == 255 {
						rgbRow[do+0] = src.Pix[so+0]
						rgbRow[do+1] = src.Pix[so+1]
						rgbRow[do+2] = src.Pix[so+2]
					} else if a == 0 {
						rgbRow[do+0] = 255
						rgbRow[do+1] = 255
						rgbRow[do+2] = 255
					} else {
						inv := 255 - a
						rgbRow[do+0] = uint8((uint32(src.Pix[so+0])*a + 255*inv + 127) / 255)
						rgbRow[do+1] = uint8((uint32(src.Pix[so+1])*a + 255*inv + 127) / 255)
						rgbRow[do+2] = uint8((uint32(src.Pix[so+2])*a + 255*inv + 127) / 255)
					}
				}
			case *image.Gray:
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				for x := 0; x < copyW; x++ {
					v := src.Pix[off+x]
					do := x * 3
					rgbRow[do+0] = v
					rgbRow[do+1] = v
					rgbRow[do+2] = v
				}
			default:
				for x := 0; x < copyW; x++ {
					r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
					do := x * 3
					if a == 0xFFFF {
						rgbRow[do+0] = uint8(r >> 8)
						rgbRow[do+1] = uint8(g >> 8)
						rgbRow[do+2] = uint8(bl >> 8)
					} else {
						// Composite premultiplied RGBA over white.
						inv := 0xFFFF - a
						rgbRow[do+0] = uint8((r + inv) >> 8)
						rgbRow[do+1] = uint8((g + inv) >> 8)
						rgbRow[do+2] = uint8((bl + inv) >> 8)
					}
				}
			}
			for x := copyW * 3; x < w*3; x++ {
				rgbRow[x] = 255
			}
			if err := pe.WriteRGBRow(rgbRow); err != nil {
				return err
			}
		} else {
			if err := pe.WriteBlankRow(); err != nil {
				return err
			}
		}
	}
	return pe.Close()
}

// Close writes the job trailer (ESC @) and flushes the underlying writer.
func (j *JobEncoder) Close() error {
	if j.closed {
		return nil
	}
	j.closed = true
	if j.started {
		if _, err := j.w.Write(EscReset); err != nil {
			return err
		}
	}
	return j.w.Flush()
}

func writePageHeader(w io.Writer, opts JobOptions) error {
	inkMode := InkModeMono2BPP
	if opts.Color {
		inkMode = InkModeColor2BPP
	}
	bidirByte := byte(0x00)
	if !opts.BiDir {
		bidirByte = 0xFF
	}
	wb := uint16(opts.Paper.WidthBytes2BPP())

	var hdr [64]byte
	n := 0
	n += copy(hdr[n:], EscEnterIJ)
	// R: 600x600 Normal Plain
	hdr[n], hdr[n+1], hdr[n+2] = 'R', 0x02, 0x02
	n += 3
	// I: ink mode ('0' mono 2bpp / '1' color 2bpp)
	hdr[n], hdr[n+1] = 'I', inkMode
	n += 2
	// M: compression mode 6
	hdr[n], hdr[n+1] = 'M', CompModeM06
	n += 2
	// D: BiDir
	hdr[n], hdr[n+1] = 'D', bidirByte
	n += 2
	// N 04 00: Regular thickness; N 05 00: Plain Paper
	hdr[n], hdr[n+1], hdr[n+2] = 'N', 0x04, 0x00
	n += 3
	hdr[n], hdr[n+1], hdr[n+2] = 'N', 0x05, 0x00
	n += 3
	// P 80 01 5D: 93 active nozzles starting at 1
	hdr[n], hdr[n+1], hdr[n+2], hdr[n+3] = 'P', 0x80, 0x01, NormalNozzleCount
	n += 4
	// T 03: Auto tray
	hdr[n], hdr[n+1] = 'T', 0x03
	n += 2
	// s <paper>: Letter=0x00, A4=0x01
	hdr[n], hdr[n+1] = 's', opts.Paper.Code
	n += 2
	// S <L><R><T><B>: margins in 600 DPI dots
	hdr[n] = 'S'
	binary.LittleEndian.PutUint16(hdr[n+1:n+3], opts.Paper.MarginLeft)
	binary.LittleEndian.PutUint16(hdr[n+3:n+5], opts.Paper.MarginRight)
	binary.LittleEndian.PutUint16(hdr[n+5:n+7], opts.Paper.MarginTop)
	binary.LittleEndian.PutUint16(hdr[n+7:n+9], opts.Paper.MarginBottom)
	n += 9
	// Y 00 00, X 00 00
	hdr[n], hdr[n+1], hdr[n+2] = 'Y', 0x00, 0x00
	n += 3
	hdr[n], hdr[n+1], hdr[n+2] = 'X', 0x00, 0x00
	n += 3
	// I <mode> (band ink mode)
	hdr[n], hdr[n+1] = 'I', inkMode
	n += 2
	// w <width_bytes>
	hdr[n] = 'w'
	binary.LittleEndian.PutUint16(hdr[n+1:n+3], wb)
	n += 3

	_, err := w.Write(hdr[:n])
	return err
}

// passBuffer holds the compressed nozzle slots for one interlaced printhead pass.
// In Mono mode slots has length 93; in Color mode slots has length 372 (93 * 4 in CMYK order).
type passBuffer struct {
	slots    [][]byte // nil entry means empty ('Z'); non-nil is M06-compressed bytes
	nonEmpty bool
}

// PageEncoder streams 600-DPI scanlines through the 4-pass 93-nozzle interlace ring buffer.
type PageEncoder struct {
	w           *bufio.Writer
	opts        JobOptions
	widthBytes  int
	totalPasses int
	slotsPerBuf int

	ht         *halftoneState
	inkScratch [4][]uint8
	packed     [4][]byte

	ring         [4]passBuffer
	nextFlush    int // 1-based pass number to flush next (1..totalPasses)
	rowsWritten  int
	closed       bool
}

func newPageEncoder(w *bufio.Writer, opts JobOptions) *PageEncoder {
	wb := opts.Paper.WidthBytes2BPP()
	slotsPerBuf := NormalNozzleCount
	planes := 1
	if opts.Color {
		slotsPerBuf = NormalNozzleCount * 4
		planes = 4
	}
	pe := &PageEncoder{
		w:           w,
		opts:        opts,
		widthBytes:  wb,
		totalPasses: opts.Paper.TotalPasses(),
		slotsPerBuf: slotsPerBuf,
		ht:          newHalftoneState(opts.Paper.Width, opts.Color),
		nextFlush:   1,
	}
	for p := 0; p < planes; p++ {
		pe.inkScratch[p] = make([]uint8, opts.Paper.Width)
		pe.packed[p] = make([]byte, wb)
	}
	for r := 0; r < 4; r++ {
		pe.ring[r].slots = make([][]byte, slotsPerBuf)
	}
	return pe
}

// interlaceSlotK computes the unique 1-based pass number and nozzle index [0..92]
// that prints scanline y on the Black (K) plane:
//   y = 93*pass - 372 + 4*noz + 3
func interlaceSlotK(y int) (pass int, noz int) {
	// Smallest pass >= 1 such that 93*pass >= y + 1 is pMin = (y + 93) / 93.
	// We need pass % 4 == (y + 1) % 4 within [pMin, pMin+3].
	pMin := y/NormalNozzleCount + 1
	want := (y + 1) & 3
	pass = pMin + ((want - (pMin & 3)) & 3)
	noz = (y - (NormalNozzleCount*pass - NormalPassSpan + 3)) >> 2
	return pass, noz
}

// interlaceSlotCMY computes the unique 1-based pass number and nozzle index [0..92]
// that prints scanline y on the Cyan, Magenta, and Yellow planes:
//   y = 93*pass - 372 + 4*noz + 1
func interlaceSlotCMY(y int) (pass int, noz int) {
	// Smallest pass >= 1 such that 93*pass >= y + 3 is pMin = (y + 2 + 93) / 93.
	// We need pass % 4 == (y + 3) % 4 within [pMin, pMin+3].
	pMin := (y+2)/NormalNozzleCount + 1
	want := (y + 3) & 3
	pass = pMin + ((want - (pMin & 3)) & 3)
	noz = (y - (NormalNozzleCount*pass - NormalPassSpan + 1)) >> 2
	return pass, noz
}

// WriteRGBRow encodes one 600-DPI sRGB scanline (3 bytes per pixel).
func (p *PageEncoder) WriteRGBRow(rgb []byte) error {
	if p.closed {
		return fmt.Errorf("page encoder is already closed")
	}
	if p.rowsWritten >= p.opts.Paper.Height {
		return nil // Ignore extra lines beyond page height.
	}
	y := p.rowsWritten
	mask := p.ht.ProcessRGBRow(rgb, p.opts.Color, p.inkScratch, p.packed)
	if mask != 0 {
		p.storeRow(y, mask)
	}
	p.rowsWritten++
	return p.maybeFlushPass()
}

// WriteGrayRow encodes one 600-DPI 8-bit grayscale scanline (0=black, 255=white).
// If the page is in Color mode, expands grayscale cleanly to pure K ink.
func (p *PageEncoder) WriteGrayRow(gray []byte) error {
	if p.closed {
		return fmt.Errorf("page encoder is already closed")
	}
	if p.rowsWritten >= p.opts.Paper.Height {
		return nil
	}
	y := p.rowsWritten
	if !p.opts.Color {
		if p.ht.ProcessGrayRow(0, gray, p.inkScratch[0], p.packed[0]) {
			p.storeRow(y, 1)
		}
	} else {
		// In Color mode, grayscale maps purely to the K plane (index 3).
		if p.ht.ProcessGrayRow(PlaneK, gray, p.inkScratch[PlaneK], p.packed[PlaneK]) {
			p.storeRow(y, 1<<PlaneK)
		}
	}
	p.rowsWritten++
	return p.maybeFlushPass()
}

// WriteBlankRow advances one completely white scanline without halftoning work.
func (p *PageEncoder) WriteBlankRow() error {
	if p.closed {
		return fmt.Errorf("page encoder is already closed")
	}
	if p.rowsWritten >= p.opts.Paper.Height {
		return nil
	}
	planes := 1
	if p.opts.Color {
		planes = 4
	}
	for pl := 0; pl < planes; pl++ {
		clear(p.ht.curErr[pl])
		clear(p.ht.nextErr[pl])
	}
	p.ht.row++
	p.rowsWritten++
	return p.maybeFlushPass()
}

func (p *PageEncoder) storeRow(y int, nonEmptyMask uint8) {
	if !p.opts.Color {
		pass, noz := interlaceSlotK(y)
		buf := &p.ring[pass&3]
		buf.slots[noz] = CompressM06(p.packed[0])
		buf.nonEmpty = true
		return
	}

	if nonEmptyMask&((1<<PlaneC)|(1<<PlaneM)|(1<<PlaneY)) != 0 {
		pass, noz := interlaceSlotCMY(y)
		buf := &p.ring[pass&3]
		base := noz * 4
		for pl := PlaneC; pl <= PlaneY; pl++ {
			if nonEmptyMask&(1<<uint(pl)) != 0 {
				buf.slots[base+pl] = CompressM06(p.packed[pl])
				buf.nonEmpty = true
			}
		}
	}
	if nonEmptyMask&(1<<PlaneK) != 0 {
		pass, noz := interlaceSlotK(y)
		buf := &p.ring[pass&3]
		buf.slots[noz*4+PlaneK] = CompressM06(p.packed[PlaneK])
		buf.nonEmpty = true
	}
}

func (p *PageEncoder) maybeFlushPass() error {
	// Pass k's last possible row is y = 93*k - 1 (nozzle 92 of K).
	// Once rowsWritten == 93*nextFlush, pass nextFlush is complete and safe to flush.
	for p.nextFlush <= p.totalPasses && p.rowsWritten >= p.nextFlush*NormalNozzleCount {
		if err := p.flushPass(p.nextFlush); err != nil {
			return err
		}
		p.nextFlush++
	}
	return nil
}

func (p *PageEncoder) flushPass(pass int) error {
	// Emit vertical feed: F 88 0E (3720 / 24000" = 93 lines @ 600 DPI).
	var feedCmd [3]byte
	feedCmd[0] = 'F'
	binary.LittleEndian.PutUint16(feedCmd[1:3], NormalPassFeedUnits)
	if _, err := p.w.Write(feedCmd[:]); err != nil {
		return err
	}

	buf := &p.ring[pass&3]
	if !buf.nonEmpty {
		return nil
	}

	// Calculate exact payload length for 'L' command.
	payloadLen := 0
	for _, s := range buf.slots {
		if s == nil {
			payloadLen += 1 // 'Z'
		} else {
			payloadLen += 3 + len(s) // 'G' + u16 len + compressed bytes
		}
	}

	// Emit band preamble: i E1 | r 00 00 | L <u32 LE payloadLen>
	var bandHdr [10]byte
	bandHdr[0], bandHdr[1] = 'i', 0xE1
	bandHdr[2], bandHdr[3], bandHdr[4] = 'r', 0x00, 0x00
	bandHdr[5] = 'L'
	binary.LittleEndian.PutUint32(bandHdr[6:10], uint32(payloadLen))
	if _, err := p.w.Write(bandHdr[:]); err != nil {
		return err
	}

	var gHdr [3]byte
	gHdr[0] = 'G'
	for idx, s := range buf.slots {
		if s == nil {
			if err := p.w.WriteByte('Z'); err != nil {
				return err
			}
		} else {
			binary.LittleEndian.PutUint16(gHdr[1:3], uint16(len(s)))
			if _, err := p.w.Write(gHdr[:]); err != nil {
				return err
			}
			if _, err := p.w.Write(s); err != nil {
				return err
			}
			buf.slots[idx] = nil
		}
	}
	buf.nonEmpty = false
	return nil
}

// Close flushes all remaining interlaced passes and writes the 0x0C form-feed byte.
func (p *PageEncoder) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	for p.nextFlush <= p.totalPasses {
		if err := p.flushPass(p.nextFlush); err != nil {
			return err
		}
		p.nextFlush++
	}
	return p.w.WriteByte(0x0C)
}
