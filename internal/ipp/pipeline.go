package ipp

import (
	"bufio"
	"bytes"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"strings"

	"mfc465cn/internal/brother"
	"mfc465cn/internal/raster"
)

// PrintIntent holds job-level print options extracted from IPP job/operation attributes.
type PrintIntent struct {
	DocumentFormat string // e.g. image/pwg-raster, image/urf, image/jpeg, image/png
	ColorMode      string // "color", "monochrome", "auto", or ""
	Media          string // "na_letter_8.5x11in", "iso_a4_210x297mm", or ""
	Copies         int
}

// EncodeDocument converts an incoming PWG Raster, Apple URF, JPEG, or PNG stream into
// Brother MFC-465CN .prn bytes and returns (prnBytes, pageCount, err).
func EncodeDocument(src io.Reader, intent PrintIntent) ([]byte, int, error) {
	br := bufio.NewReaderSize(src, 64*1024)
	magic, err := br.Peek(8)
	if err != nil && err != io.EOF {
		return nil, 0, fmt.Errorf("peek document: %w", err)
	}
	if len(magic) == 0 {
		return nil, 0, nil
	}

	// Detect raster format from magic bytes first (handles application/octet-stream cleanly).
	isPWG := len(magic) >= 4 && (string(magic[:4]) == "RaS2" || string(magic[:4]) == "2SaR")
	isURF := len(magic) >= 8 && string(magic[:8]) == "UNIRAST\x00"

	if isPWG || isURF ||
		intent.DocumentFormat == "image/pwg-raster" ||
		intent.DocumentFormat == "image/urf" {
		return encodeRasterDocument(br, intent)
	}
	return encodeStandardImageDocument(br, intent)
}

func encodeRasterDocument(r io.Reader, intent PrintIntent) ([]byte, int, error) {
	rr, err := raster.NewReader(r)
	if err != nil {
		return nil, 0, err
	}

	var out bytes.Buffer
	enc := brother.NewJobEncoder(&out)
	pages := 0

	for {
		ph, err := rr.NextPage()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, pages, fmt.Errorf("read raster page %d header: %w", pages+1, err)
		}

		paper := resolvePaper(intent.Media, ph)
		isColor := resolveColor(intent.ColorMode, ph.IsColor())
		opts := brother.JobOptions{
			Paper: paper,
			Color: isColor,
			BiDir: true,
		}

		if err := streamRasterPage(rr, ph, enc, opts); err != nil {
			return nil, pages, fmt.Errorf("encode raster page %d: %w", ph.PageNumber, err)
		}
		pages++
	}

	if err := enc.Close(); err != nil {
		return nil, pages, fmt.Errorf("close job encoder: %w", err)
	}
	return out.Bytes(), pages, nil
}

// streamRasterPage maps a decoded PWG/URF page (at 300 DPI, 600 DPI, etc., either full-page
// with margins or printable-area) onto the exact 600-DPI Brother printable grid row-by-row.
func streamRasterPage(rr *raster.Reader, ph *raster.PageHeader, enc *brother.JobEncoder, opts brother.JobOptions) error {
	pe, err := enc.StartPage(opts)
	if err != nil {
		return err
	}

	xDPI := ph.XResDPI
	yDPI := ph.YResDPI
	if xDPI <= 0 {
		xDPI = 600
	}
	if yDPI <= 0 {
		yDPI = 600
	}

	// Determine whether incoming page includes physical paper margins (standard for PWG/URF).
	scaledW := float64(ph.Width) * 600.0 / float64(xDPI)
	scaledH := float64(ph.Height) * 600.0 / float64(yDPI)
	var cropLeft, cropTop float64
	if scaledW > float64(opts.Paper.Width)+50 || scaledH > float64(opts.Paper.Height)+50 {
		cropLeft = float64(opts.Paper.MarginLeft) * float64(xDPI) / 600.0
		cropTop = float64(opts.Paper.MarginTop) * float64(yDPI) / 600.0
	}

	dstW := opts.Paper.Width
	dstH := opts.Paper.Height
	srcW := ph.Width
	srcH := ph.Height

	// Precompute source X index for each destination X pixel (nearest-neighbor at exact DPI ratio).
	xMap := make([]int, dstW)
	for dx := 0; dx < dstW; dx++ {
		sx := int(math.Floor(cropLeft + float64(dx)*float64(xDPI)/600.0))
		if sx < 0 || sx >= srcW {
			xMap[dx] = -1
		} else {
			xMap[dx] = sx
		}
	}

	srcRow := make([]byte, srcW*3)
	dstRow := make([]byte, dstW*3)
	curSrcY := -1

	ensureSrcRow := func(targetY int) error {
		for curSrcY < targetY {
			if err := rr.ReadRGBRow(srcRow); err != nil {
				return err
			}
			curSrcY++
		}
		return nil
	}

	// Fast path when 600 DPI 1:1 horizontal mapping with simple left crop.
	fastX1to1 := xDPI == 600
	cropLeftInt := int(math.Floor(cropLeft))

	for dy := 0; dy < dstH; dy++ {
		sy := int(math.Floor(cropTop + float64(dy)*float64(yDPI)/600.0))
		if sy < 0 || sy >= srcH {
			if err := pe.WriteBlankRow(); err != nil {
				return err
			}
			continue
		}
		if err := ensureSrcRow(sy); err != nil {
			return err
		}

		if fastX1to1 && cropLeftInt >= 0 && cropLeftInt+dstW <= srcW {
			off := cropLeftInt * 3
			if err := pe.WriteRGBRow(srcRow[off : off+dstW*3]); err != nil {
				return err
			}
			continue
		}

		for dx := 0; dx < dstW; dx++ {
			sx := xMap[dx]
			do := dx * 3
			if sx < 0 {
				dstRow[do+0] = 255
				dstRow[do+1] = 255
				dstRow[do+2] = 255
			} else {
				so := sx * 3
				dstRow[do+0] = srcRow[so+0]
				dstRow[do+1] = srcRow[so+1]
				dstRow[do+2] = srcRow[so+2]
			}
		}
		if err := pe.WriteRGBRow(dstRow); err != nil {
			return err
		}
	}

	return pe.Close()
}

func encodeStandardImageDocument(r io.Reader, intent PrintIntent) ([]byte, int, error) {
	img, _, err := image.Decode(r)
	if err != nil {
		return nil, 0, fmt.Errorf("decode image: %w", err)
	}
	paper := resolvePaperFromName(intent.Media)
	_, isGray := img.(*image.Gray)
	isColor := resolveColor(intent.ColorMode, !isGray)

	// Scale image proportionally to fit centered on the printable page if needed.
	scaled := fitImageCentered(img, paper.Width, paper.Height)
	opts := brother.JobOptions{
		Paper: paper,
		Color: isColor,
		BiDir: true,
	}
	var out bytes.Buffer
	enc := brother.NewJobEncoder(&out)
	if err := enc.EncodeImage(opts, scaled); err != nil {
		return nil, 0, err
	}
	if err := enc.Close(); err != nil {
		return nil, 0, err
	}
	return out.Bytes(), 1, nil
}

func fitImageCentered(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for i := range dst.Pix {
		dst.Pix[i] = 255
	}
	if sw == 0 || sh == 0 {
		return dst
	}
	scaleX := float64(dstW) / float64(sw)
	scaleY := float64(dstH) / float64(sh)
	scale := scaleX
	if scaleY < scale {
		scale = scaleY
	}
	tw := int(float64(sw)*scale + 0.5)
	th := int(float64(sh)*scale + 0.5)
	if tw > dstW {
		tw = dstW
	}
	if th > dstH {
		th = dstH
	}
	ox := (dstW - tw) / 2
	oy := (dstH - th) / 2
	for y := 0; y < th; y++ {
		sy := sb.Min.Y + (y*sh)/th
		for x := 0; x < tw; x++ {
			sx := sb.Min.X + (x*sw)/tw
			r, g, b, a := src.At(sx, sy).RGBA()
			inv := 0xFFFF - a
			o := dst.PixOffset(ox+x, oy+y)
			dst.Pix[o+0] = uint8((r + inv) >> 8)
			dst.Pix[o+1] = uint8((g + inv) >> 8)
			dst.Pix[o+2] = uint8((b + inv) >> 8)
			dst.Pix[o+3] = 255
		}
	}
	return dst
}

func resolvePaperFromName(media string) brother.PaperSpec {
	m := strings.ToLower(media)
	if strings.Contains(m, "a4") {
		return brother.PaperA4
	}
	return brother.PaperLetter
}

func resolvePaper(media string, ph *raster.PageHeader) brother.PaperSpec {
	if media != "" {
		return resolvePaperFromName(media)
	}
	// Auto-detect from page physical dimensions if PageSizePt is populated.
	// Letter is 612x792 pt (aspect 1.294), A4 is 595x842 pt (aspect 1.415).
	if ph.PageSizePtW > 0 && ph.PageSizePtH > 0 {
		if ph.PageSizePtH > 815 {
			return brother.PaperA4
		}
		return brother.PaperLetter
	}
	if ph.Width > 0 && ph.Height > 0 {
		aspect := float64(ph.Height) / float64(ph.Width)
		if aspect > 1.36 {
			return brother.PaperA4
		}
	}
	return brother.PaperLetter
}

func resolveColor(colorMode string, pageIsColor bool) bool {
	switch strings.ToLower(colorMode) {
	case "monochrome", "process-monochrome":
		return false
	case "color":
		return true
	default:
		return pageIsColor
	}
}
