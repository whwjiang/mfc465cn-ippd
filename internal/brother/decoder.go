package brother

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
)

// Command records a single parsed wire command for diagnostics and diffing.
type Command struct {
	Offset int
	Name   string
	Detail string
	Raw    []byte
}

// Job represents a fully parsed Brother MFC-465CN wire stream.
type Job struct {
	LeadingZeros int
	Commands     []Command
	Pages        []*Page
}

// Page represents a single decoded page from a wire stream.
type Page struct {
	Index        int
	ResX, ResY   byte
	InkMode      byte // '0' (2bpp mono), '1' (2bpp color), 0x00, 0x10
	Compression  byte // 0x06
	BiDir        bool
	Thickness    byte
	Media        byte
	NozzleStart  byte
	NozzleCount  byte
	Tray         byte
	PaperCode    byte
	CustomLen    uint16
	MarginLeft   uint16
	MarginRight  uint16
	MarginTop    uint16
	MarginBottom uint16
	OriginY      uint16
	OriginX      uint16
	WidthBytes   uint16

	FeedCount     int
	TotalFeed24k  int
	BandCount     int
	NonEmptyLines int
	Commands      []Command

	// Reconstructed 600-DPI page dimensions and per-plane 2-bit droplet grids (values 0..3).
	// Planes[PlaneC/M/Y/K] is nil if unused on this page; otherwise length Width*Height.
	Width  int
	Height int
	Planes [4][]uint8
}

// IsColor returns true if the page uses 4-plane CMYK ink mode.
func (p *Page) IsColor() bool {
	return p.InkMode == InkModeColor2BPP || p.InkMode == InkModeColor1BPP
}

// BitsPerPixel returns 2 for multi-droplet modes ('0'/'1') and 1 otherwise.
func (p *Page) BitsPerPixel() int {
	if p.InkMode == InkModeMono2BPP || p.InkMode == InkModeColor2BPP {
		return 2
	}
	return 1
}

// ensureDimensions initializes Width and Height from known paper geometry or line width.
func (p *Page) ensureDimensions() {
	if p.Width > 0 && p.Height > 0 {
		return
	}
	if spec, ok := PaperByCode(p.PaperCode); ok {
		p.Width = spec.Width
		p.Height = spec.Height
		return
	}
	// Fallback from wire line width and feed total.
	if p.BitsPerPixel() == 2 {
		p.Width = int(p.WidthBytes) * 4
	} else {
		p.Width = int(p.WidthBytes) * 8
	}
	if p.Width == 0 {
		p.Width = PaperLetter.Width
	}
	p.Height = PaperLetter.Height
}

func (p *Page) ensurePlane(plane int) []uint8 {
	p.ensureDimensions()
	if p.Planes[plane] == nil {
		p.Planes[plane] = make([]uint8, p.Width*p.Height)
	}
	return p.Planes[plane]
}

// writeScanline unpacks one decompressed raster line into the specified plane at row y.
func (p *Page) writeScanline(plane, y int, raw []byte) {
	if y < 0 {
		return
	}
	p.ensureDimensions()
	if y >= p.Height {
		// Expand height dynamically if a non-standard page extends beyond estimate.
		newH := y + 1
		for pl := 0; pl < 4; pl++ {
			if p.Planes[pl] != nil {
				grown := make([]uint8, p.Width*newH)
				copy(grown, p.Planes[pl])
				p.Planes[pl] = grown
			}
		}
		p.Height = newH
	}
	dst := p.ensurePlane(plane)
	rowOff := y * p.Width
	bpp := p.BitsPerPixel()
	if bpp == 2 {
		for bx, b := range raw {
			if b == 0 {
				continue
			}
			x0 := bx * 4
			for k := 0; k < 4; k++ {
				x := x0 + k
				if x >= p.Width {
					break
				}
				v := (b >> uint(6-2*k)) & 0x03
				if v != 0 {
					dst[rowOff+x] = v
				}
			}
		}
	} else {
		for bx, b := range raw {
			if b == 0 {
				continue
			}
			x0 := bx * 8
			for k := 0; k < 8; k++ {
				x := x0 + k
				if x >= p.Width {
					break
				}
				if (b>>(7-uint(k)))&1 != 0 {
					dst[rowOff+x] = 3
				}
			}
		}
	}
}

// Decode parses a complete Brother MFC-465CN .prn wire stream.
func Decode(r io.Reader) (*Job, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}
	return DecodeBytes(data)
}

// DecodeBytes parses a complete Brother MFC-465CN .prn byte slice.
func DecodeBytes(d []byte) (*Job, error) {
	job := &Job{}
	n := len(d)
	i := 0

	// Skip leading null preamble.
	for i < n && d[i] == 0x00 {
		i++
	}
	job.LeadingZeros = i
	if i > 0 {
		job.Commands = append(job.Commands, Command{
			Offset: 0,
			Name:   "PREAMBLE",
			Detail: fmt.Sprintf("%d x 0x00", i),
		})
	}

	var cur *Page
	var lastRightTrim uint16

	newPage := func() *Page {
		pg := &Page{
			Index:       len(job.Pages) + 1,
			NozzleCount: NormalNozzleCount,
			NozzleStart: 1,
		}
		job.Pages = append(job.Pages, pg)
		return pg
	}

	addCmd := func(c Command) {
		job.Commands = append(job.Commands, c)
		if cur != nil {
			cur.Commands = append(cur.Commands, c)
		}
	}

	need := func(count int) error {
		if i+count > n {
			return fmt.Errorf("unexpected EOF at offset %d (need %d bytes, have %d)", i, count, n-i)
		}
		return nil
	}

	for i < n {
		off := i
		b := d[i]

		switch b {
		case 0x1B: // ESC
			if i+5 <= n && bytes.Equal(d[i:i+5], EscEnterIJ) {
				// Start a new page if we've already seen ESC @ (job init) or finished previous page.
				// During job preamble: ESC_IJ, ESC_@, ESC_IJ -> first page begins at second ESC_IJ.
				addCmd(Command{Offset: off, Name: "ESC_IJ", Detail: "enter Brother IJ mode", Raw: d[i : i+5]})
				i += 5
			} else if i+2 <= n && bytes.Equal(d[i:i+2], EscReset) {
				addCmd(Command{Offset: off, Name: "ESC_RESET", Detail: "ESC @ reset", Raw: d[i : i+2]})
				cur = nil
				i += 2
			} else {
				end := min(i+8, n)
				return nil, fmt.Errorf("unknown ESC sequence at offset %d: %x", i, d[i:end])
			}

		case 0x0C: // Form Feed
			if cur == nil {
				cur = newPage()
			}
			cur.ensureDimensions()
			addCmd(Command{Offset: off, Name: "FF", Detail: fmt.Sprintf("eject page %d", cur.Index), Raw: d[i : i+1]})
			cur = nil
			i++

		case 'R':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.ResX, cur.ResY = d[i+1], d[i+2]
			addCmd(Command{Offset: off, Name: "R", Detail: fmt.Sprintf("resolution x=%#02x y=%#02x", d[i+1], d[i+2]), Raw: d[i : i+3]})
			i += 3

		case 'I':
			if err := need(2); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.InkMode = d[i+1]
			desc := fmt.Sprintf("mode=%#02x", d[i+1])
			switch d[i+1] {
			case InkModeMono2BPP:
				desc = "'0' (2bpp Mono)"
			case InkModeColor2BPP:
				desc = "'1' (2bpp Color)"
			case InkModeMono1BPP:
				desc = "0x00 (1bpp Mono)"
			case InkModeColor1BPP:
				desc = "0x10 (1bpp Color)"
			}
			addCmd(Command{Offset: off, Name: "I", Detail: desc, Raw: d[i : i+2]})
			i += 2

		case 'M':
			if err := need(2); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.Compression = d[i+1]
			addCmd(Command{Offset: off, Name: "M", Detail: fmt.Sprintf("compression=%#02x", d[i+1]), Raw: d[i : i+2]})
			i += 2

		case 'D':
			if err := need(2); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.BiDir = d[i+1] == 0x00
			addCmd(Command{Offset: off, Name: "D", Detail: fmt.Sprintf("bidir=%v (%#02x)", cur.BiDir, d[i+1]), Raw: d[i : i+2]})
			i += 2

		case 'N':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			key, val := d[i+1], d[i+2]
			switch key {
			case 0x04:
				cur.Thickness = val
			case 0x05:
				cur.Media = val
			}
			addCmd(Command{Offset: off, Name: "N", Detail: fmt.Sprintf("attr[%#02x]=%#02x", key, val), Raw: d[i : i+3]})
			i += 3

		case 'P':
			if err := need(4); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.NozzleStart = d[i+2]
			cur.NozzleCount = d[i+3]
			addCmd(Command{Offset: off, Name: "P", Detail: fmt.Sprintf("sub=%#02x start=%d nozzles=%d", d[i+1], d[i+2], d[i+3]), Raw: d[i : i+4]})
			i += 4

		case 'T':
			if err := need(2); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.Tray = d[i+1]
			addCmd(Command{Offset: off, Name: "T", Detail: fmt.Sprintf("tray=%#02x", d[i+1]), Raw: d[i : i+2]})
			i += 2

		case 's':
			if err := need(2); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.PaperCode = d[i+1]
			if d[i+1] == 0xFF {
				if err := need(4); err != nil {
					return nil, err
				}
				cur.CustomLen = binary.LittleEndian.Uint16(d[i+2 : i+4])
				addCmd(Command{Offset: off, Name: "s", Detail: fmt.Sprintf("paper=custom len=%d", cur.CustomLen), Raw: d[i : i+4]})
				i += 4
			} else {
				pname := fmt.Sprintf("code=%#02x", d[i+1])
				if spec, ok := PaperByCode(d[i+1]); ok {
					pname = fmt.Sprintf("%s (%#02x)", spec.Name, d[i+1])
				}
				addCmd(Command{Offset: off, Name: "s", Detail: "paper=" + pname, Raw: d[i : i+2]})
				i += 2
			}

		case 'S':
			if err := need(9); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.MarginLeft = binary.LittleEndian.Uint16(d[i+1 : i+3])
			cur.MarginRight = binary.LittleEndian.Uint16(d[i+3 : i+5])
			cur.MarginTop = binary.LittleEndian.Uint16(d[i+5 : i+7])
			cur.MarginBottom = binary.LittleEndian.Uint16(d[i+7 : i+9])
			addCmd(Command{
				Offset: off,
				Name:   "S",
				Detail: fmt.Sprintf("margins L=%d R=%d T=%d B=%d", cur.MarginLeft, cur.MarginRight, cur.MarginTop, cur.MarginBottom),
				Raw:    d[i : i+9],
			})
			i += 9

		case 'Y':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.OriginY = binary.LittleEndian.Uint16(d[i+1 : i+3])
			addCmd(Command{Offset: off, Name: "Y", Detail: fmt.Sprintf("origin_y=%d", cur.OriginY), Raw: d[i : i+3]})
			i += 3

		case 'X':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.OriginX = binary.LittleEndian.Uint16(d[i+1 : i+3])
			addCmd(Command{Offset: off, Name: "X", Detail: fmt.Sprintf("origin_x=%d", cur.OriginX), Raw: d[i : i+3]})
			i += 3

		case 'w':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			cur.WidthBytes = binary.LittleEndian.Uint16(d[i+1 : i+3])
			addCmd(Command{Offset: off, Name: "w", Detail: fmt.Sprintf("width_bytes=%d", cur.WidthBytes), Raw: d[i : i+3]})
			i += 3

		case 'F':
			if err := need(3); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			dy := binary.LittleEndian.Uint16(d[i+1 : i+3])
			cur.FeedCount++
			cur.TotalFeed24k += int(dy)
			addCmd(Command{
				Offset: off,
				Name:   "F",
				Detail: fmt.Sprintf("feed=%d/24000\" (%.1f lines @600dpi, pos=%.1f)", dy, float64(dy)/FeedUnitsPerDot600, float64(cur.TotalFeed24k)/FeedUnitsPerDot600),
				Raw:    d[i : i+3],
			})
			i += 3

		case 'i':
			if err := need(2); err != nil {
				return nil, err
			}
			addCmd(Command{Offset: off, Name: "i", Detail: fmt.Sprintf("band_start=%#02x", d[i+1]), Raw: d[i : i+2]})
			i += 2

		case 'r':
			if err := need(3); err != nil {
				return nil, err
			}
			lastRightTrim = binary.LittleEndian.Uint16(d[i+1 : i+3])
			addCmd(Command{Offset: off, Name: "r", Detail: fmt.Sprintf("right_trim=%d px", lastRightTrim), Raw: d[i : i+3]})
			i += 3

		case 'L':
			if err := need(5); err != nil {
				return nil, err
			}
			if cur == nil {
				cur = newPage()
			}
			blen := int(binary.LittleEndian.Uint32(d[i+1 : i+5]))
			if err := need(5 + blen); err != nil {
				return nil, err
			}
			payload := d[i+5 : i+5+blen]
			nonEmpty, totalSlots, err := decodeBand(cur, payload)
			if err != nil {
				return nil, fmt.Errorf("band at offset %d (page %d, pos600=%.1f): %w", off, cur.Index, float64(cur.TotalFeed24k)/FeedUnitsPerDot600, err)
			}
			cur.BandCount++
			cur.NonEmptyLines += nonEmpty
			addCmd(Command{
				Offset: off,
				Name:   "L",
				Detail: fmt.Sprintf("band_bytes=%d slots=%d non_empty=%d right_trim=%d", blen, totalSlots, nonEmpty, lastRightTrim),
			})
			i += 5 + blen

		default:
			end := min(i+16, n)
			return nil, fmt.Errorf("unknown command %#02x (%q) at offset %d: %x", b, b, i, d[i:end])
		}
	}

	return job, nil
}

func decodeBand(pg *Page, payload []byte) (nonEmpty int, totalSlots int, err error) {
	if pg.Compression != CompModeM06 {
		return 0, 0, fmt.Errorf("unsupported compression mode %#02x (only M=0x06 supported)", pg.Compression)
	}
	if pg.TotalFeed24k%FeedUnitsPerDot600 != 0 {
		return 0, 0, fmt.Errorf("unaligned feed position %d (not multiple of %d)", pg.TotalFeed24k, FeedUnitsPerDot600)
	}
	pos600 := pg.TotalFeed24k / FeedUnitsPerDot600
	nozzles := int(pg.NozzleCount)
	if nozzles == 0 {
		nozzles = NormalNozzleCount
	}
	span := nozzles * NormalNozzlePitch
	isColor := pg.IsColor()

	j := 0
	n := len(payload)
	slot := 0
	for j < n {
		op := payload[j]
		switch op {
		case 'Z':
			j++
		case 'G':
			if j+3 > n {
				return 0, 0, fmt.Errorf("truncated 'G' header at band offset %d", j)
			}
			glen := int(binary.LittleEndian.Uint16(payload[j+1 : j+3]))
			j += 3
			if j+glen > n {
				return 0, 0, fmt.Errorf("truncated 'G' data at band offset %d (need %d, have %d)", j, glen, n-j)
			}
			raw, derr := DecompressM06(payload[j:j+glen], int(pg.WidthBytes))
			if derr != nil {
				return 0, 0, fmt.Errorf("slot %d: %w", slot, derr)
			}
			j += glen
			nonEmpty++

			var noz, plane, y int
			if isColor {
				noz = slot / 4
				plane = slot % 4
				if plane == PlaneK {
					y = pos600 - span + NormalNozzlePitch*noz + 3
				} else {
					y = pos600 - span + NormalNozzlePitch*noz + 1
				}
			} else {
				noz = slot
				plane = PlaneK
				y = pos600 - span + NormalNozzlePitch*noz + 3
			}
			pg.writeScanline(plane, y, raw)

		default:
			return 0, 0, fmt.Errorf("unknown raster op %#02x at band offset %d", op, j)
		}
		slot++
	}
	return nonEmpty, slot, nil
}

// RenderRGBA composites the decoded C, M, Y, K 2-bit droplet planes into an RGB preview image.
// Each 2-bit droplet value (0..3) maps linearly to ink coverage (0, 1/3, 2/3, 1) using
// standard subtractive CMYK-to-RGB conversion:
//   R = 255 * (1 - C) * (1 - K)
//   G = 255 * (1 - M) * (1 - K)
//   B = 255 * (1 - Y) * (1 - K)
func (p *Page) RenderRGBA() *image.RGBA {
	p.ensureDimensions()
	img := image.NewRGBA(image.Rect(0, 0, p.Width, p.Height))
	pC := p.Planes[PlaneC]
	pM := p.Planes[PlaneM]
	pY := p.Planes[PlaneY]
	pK := p.Planes[PlaneK]

	// Fast fill white if completely blank.
	if pC == nil && pM == nil && pY == nil && pK == nil {
		for i := 0; i < len(img.Pix); i++ {
			img.Pix[i] = 0xFF
		}
		return img
	}

	// Map 2-bit level (0..3) -> remaining reflectance numerator (3, 2, 1, 0) out of 3.
	// Product of two reflectance fractions (r1/3)*(r2/3) * 255 = (r1*r2*255 + 4) / 9.
	var lut [4][4]uint8
	for ink := 0; ink < 4; ink++ {
		for k := 0; k < 4; k++ {
			lut[ink][k] = uint8(((3-ink)*(3-k)*255 + 4) / 9)
		}
	}

	pix := img.Pix
	total := p.Width * p.Height
	for idx := 0; idx < total; idx++ {
		var c, m, y, k uint8
		if pC != nil {
			c = pC[idx]
		}
		if pM != nil {
			m = pM[idx]
		}
		if pY != nil {
			y = pY[idx]
		}
		if pK != nil {
			k = pK[idx]
		}
		o := idx * 4
		pix[o+0] = lut[c][k]
		pix[o+1] = lut[m][k]
		pix[o+2] = lut[y][k]
		pix[o+3] = 0xFF
	}
	return img
}

// RenderPlane renders a single ink plane (PlaneC/M/Y/K) as a grayscale image (255=white, 0=max ink).
func (p *Page) RenderPlane(plane int) *image.Gray {
	p.ensureDimensions()
	img := image.NewGray(image.Rect(0, 0, p.Width, p.Height))
	pl := p.Planes[plane]
	if pl == nil {
		for i := range img.Pix {
			img.Pix[i] = 0xFF
		}
		return img
	}
	levels := [4]uint8{255, 170, 85, 0}
	for i, v := range pl {
		img.Pix[i] = levels[v&0x03]
	}
	return img
}

// NonZeroPixels returns the count of non-zero droplets in the given plane.
func (p *Page) NonZeroPixels(plane int) int {
	pl := p.Planes[plane]
	if pl == nil {
		return 0
	}
	cnt := 0
	for _, v := range pl {
		if v != 0 {
			cnt++
		}
	}
	return cnt
}

// BoundingBox returns the inclusive bounding box (minX, minY, maxX, maxY, ok) of non-zero ink
// across all planes (or a single plane if plane >= 0).
func (p *Page) BoundingBox(plane int) (minX, minY, maxX, maxY int, ok bool) {
	p.ensureDimensions()
	minX, minY = p.Width, p.Height
	maxX, maxY = -1, -1

	start, end := 0, 4
	if plane >= 0 && plane < 4 {
		start, end = plane, plane+1
	}
	for pl := start; pl < end; pl++ {
		buf := p.Planes[pl]
		if buf == nil {
			continue
		}
		for y := 0; y < p.Height; y++ {
			row := buf[y*p.Width : (y+1)*p.Width]
			for x, v := range row {
				if v != 0 {
					if x < minX {
						minX = x
					}
					if x > maxX {
						maxX = x
					}
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
					ok = true
				}
			}
		}
	}
	return minX, minY, maxX, maxY, ok
}

// PlaneName returns a short label for a plane index.
func PlaneName(plane int) string {
	switch plane {
	case PlaneC:
		return "C"
	case PlaneM:
		return "M"
	case PlaneY:
		return "Y"
	case PlaneK:
		return "K"
	default:
		return "?"
	}
}

// ColorAt returns the composited RGBA pixel at (x, y) for convenient test assertions.
func (p *Page) ColorAt(x, y int) color.RGBA {
	idx := y*p.Width + x
	var c, m, yv, k uint8
	if p.Planes[PlaneC] != nil {
		c = p.Planes[PlaneC][idx]
	}
	if p.Planes[PlaneM] != nil {
		m = p.Planes[PlaneM][idx]
	}
	if p.Planes[PlaneY] != nil {
		yv = p.Planes[PlaneY][idx]
	}
	if p.Planes[PlaneK] != nil {
		k = p.Planes[PlaneK][idx]
	}
	return color.RGBA{
		R: uint8(((3-int(c))*(3-int(k))*255 + 4) / 9),
		G: uint8(((3-int(m))*(3-int(k))*255 + 4) / 9),
		B: uint8(((3-int(yv))*(3-int(k))*255 + 4) / 9),
		A: 255,
	}
}
