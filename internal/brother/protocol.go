package brother

import "fmt"

// Wire protocol constants for Brother MFC-465CN Plain Paper / Normal modes.
const (
	PreambleNullBytes = 3328 // 13 * 256 zero bytes

	// FeedUnitsPerInch is the vertical feed resolution used by the 'F' command.
	FeedUnitsPerInch = 24000
	// FeedUnitsPerDot600 is 24000 / 600 = 40 feed units per 600-DPI scanline.
	FeedUnitsPerDot600 = 40

	// NormalNozzleCount is the number of active nozzles per pass in Plain/Normal mode (0x5D).
	NormalNozzleCount = 93
	// NormalNozzlePitch is the vertical spacing between adjacent nozzles in 600-DPI dots.
	NormalNozzlePitch = 4
	// NormalPassSpan is NormalNozzleCount * NormalNozzlePitch = 372 dots at 600 DPI.
	NormalPassSpan = NormalNozzleCount * NormalNozzlePitch
	// NormalPassFeedUnits is 93 * 40 = 3720 (0x0E88) in 1/24000" units.
	NormalPassFeedUnits = NormalNozzleCount * FeedUnitsPerDot600

	// Ink/color mode bytes for the 'I' command.
	InkModeMono1BPP  byte = 0x00
	InkModeColor1BPP byte = 0x10
	InkModeMono2BPP  byte = '0' // 0x30
	InkModeColor2BPP byte = '1' // 0x31

	// Compression mode bytes for the 'M' command.
	CompModeM06      byte = 0x06 // 4-byte-aware RLE/literal
	CompModePackBits byte = 0x07 // Byte PackBits
	CompModeZeroSkip byte = 0x08 // Zero-skip RLE

	// Plane indices in Color mode (order inside each 4-slot nozzle group).
	PlaneC = 0
	PlaneM = 1
	PlaneY = 2
	PlaneK = 3
)

// EscEnterIJ switches the printer into Brother inkjet raster command mode.
var EscEnterIJ = []byte{0x1B, 0x7C, 0x01, 0x00, 0x09}

// EscReset resets the printer at the start and end of a job.
var EscReset = []byte{0x1B, 0x40}

// PaperSpec describes a supported media size at 600 DPI.
type PaperSpec struct {
	Name         string
	Code         byte   // 's' command media code
	Width        int    // Printable width in 600-DPI pixels
	Height       int    // Printable height in 600-DPI pixels
	MarginLeft   uint16 // 'S' command margins in 600-DPI dots
	MarginRight  uint16
	MarginTop    uint16
	MarginBottom uint16
}

// WidthBytes2BPP returns the uncompressed raster line width in bytes for 2bpp mode.
func (p PaperSpec) WidthBytes2BPP() int {
	return ((p.Width + 7) / 8) * 2
}

// TotalPasses returns the total number of 93-line head-advance passes for the page.
func (p PaperSpec) TotalPasses() int {
	return p.Height/NormalNozzleCount + NormalNozzlePitch
}

var (
	PaperLetter = PaperSpec{
		Name:         "Letter",
		Code:         0x00,
		Width:        4860,
		Height:       6360,
		MarginLeft:   116,
		MarginRight:  115,
		MarginTop:    132,
		MarginBottom: 133,
	}
	PaperA4 = PaperSpec{
		Name:         "A4",
		Code:         0x01,
		Width:        4720,
		Height:       6780,
		MarginLeft:   116,
		MarginRight:  113,
		MarginTop:    132,
		MarginBottom: 130,
	}
)

// PaperByCode looks up a known PaperSpec by its 's' command byte.
func PaperByCode(code byte) (PaperSpec, bool) {
	switch code {
	case PaperLetter.Code:
		return PaperLetter, true
	case PaperA4.Code:
		return PaperA4, true
	default:
		return PaperSpec{}, false
	}
}

// DecompressM06 decompresses a Brother M=0x06 (4-byte-aware RLE/literal) raster line.
func DecompressM06(src []byte, expectedLen int) ([]byte, error) {
	out := make([]byte, 0, expectedLen)
	i := 0
	n := len(src)
	for i < n {
		op := src[i]
		i++
		if op < 0x80 {
			cnt := int(op) + 1
			if i+cnt > n {
				return nil, fmt.Errorf("m06 literal truncated: need %d bytes at offset %d (len %d)", cnt, i, n)
			}
			out = append(out, src[i:i+cnt]...)
			i += cnt
		} else {
			patLen := int(op&0x03) + 1
			rep := int((op>>2)&0x1F) + 1
			if i+patLen > n {
				return nil, fmt.Errorf("m06 repeat pattern truncated: need %d bytes at offset %d (len %d)", patLen, i, n)
			}
			pat := src[i : i+patLen]
			i += patLen
			for r := 0; r < rep; r++ {
				out = append(out, pat...)
			}
		}
	}
	if expectedLen > 0 && len(out) != expectedLen {
		return nil, fmt.Errorf("m06 decompressed length mismatch: got %d, want %d", len(out), expectedLen)
	}
	return out, nil
}
