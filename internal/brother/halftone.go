package brother

import "math"

// halftoneState holds per-plane serpentine Floyd-Steinberg error-diffusion buffers
// for 4-level (2-bit per pixel: 0, 1, 2, 3) droplet quantization.
type halftoneState struct {
	width int
	row   int
	// Two alternating error rows per plane (padded by +2 for boundary-free access).
	curErr  [4][]int16
	nextErr [4][]int16
	// Plain-paper dot-gain gamma LUT mapping linear ink request (0..255) -> droplet drive (0..255).
	inkLUT [256]uint8
}

func newHalftoneState(width int, color bool) *halftoneState {
	h := &halftoneState{width: width}
	planes := 1
	if color {
		planes = 4
	}
	for p := 0; p < planes; p++ {
		h.curErr[p] = make([]int16, width+2)
		h.nextErr[p] = make([]int16, width+2)
	}
	// Clean-room plain-paper dot-gain compensation (gamma 1.25):
	// keeps 0 -> 0 (pure white) and 255 -> 255 (solid), while preventing
	// midtone darkening caused by inkjet droplet spread on uncoated plain paper.
	h.inkLUT[0] = 0
	h.inkLUT[255] = 255
	for i := 1; i < 255; i++ {
		v := math.Pow(float64(i)/255.0, 1.25) * 255.0
		iv := int(math.Round(v))
		if iv < 1 {
			iv = 1
		}
		if iv > 255 {
			iv = 255
		}
		h.inkLUT[i] = uint8(iv)
	}
	return h
}

// rgbToCMYK performs clean-room sRGB -> CMYK separation with full GCR (gray component
// replacement) and plain-paper total ink limiting.
// Pure black (0,0,0) maps exclusively to K=255 (C=M=Y=0); pure white maps to (0,0,0,0).
func rgbToCMYK(r, g, b uint8) (c, m, y, k uint8) {
	c0 := 255 - int(r)
	m0 := 255 - int(g)
	y0 := 255 - int(b)
	if (c0 | m0 | y0) == 0 {
		return 0, 0, 0, 0
	}
	k0 := c0
	if m0 < k0 {
		k0 = m0
	}
	if y0 < k0 {
		k0 = y0
	}
	ci := c0 - k0
	mi := m0 - k0
	yi := y0 - k0
	ki := k0

	// Plain-paper total ink limit: cap sum of C+M+Y+K at 480 (~188% coverage).
	// Leaves single primaries and black at full 255, and 2-ink primaries (R/G/B)
	// at 240+240 so plain paper dries cleanly without bleed or cockling.
	const maxInkSum = 480
	sum := ci + mi + yi + ki
	if sum > maxInkSum {
		scale := maxInkSum
		ci = (ci*scale + sum/2) / sum
		mi = (mi*scale + sum/2) / sum
		yi = (yi*scale + sum/2) / sum
		ki = (ki*scale + sum/2) / sum
	}
	return uint8(ci), uint8(mi), uint8(yi), uint8(ki)
}

// rgbToGrayInk converts sRGB to grayscale ink density (0 = white, 255 = black)
// using Rec. 709 luminance weights.
func rgbToGrayInk(r, g, b uint8) uint8 {
	if r == 255 && g == 255 && b == 255 {
		return 0
	}
	if r == 0 && g == 0 && b == 0 {
		return 255
	}
	// Y = 0.2126*R + 0.7152*G + 0.0722*B
	luma := (54*int(r) + 183*int(g) + 19*int(b) + 128) >> 8
	if luma > 255 {
		luma = 255
	}
	return uint8(255 - luma)
}

// quantize2BPP quantizes an adjusted ink value into 4 droplet levels (0..3)
// with reconstruction values {0, 85, 170, 255} and returns (level, error).
func quantize2BPP(val int) (uint8, int) {
	switch {
	case val < 43:
		return 0, val
	case val < 128:
		return 1, val - 85
	case val < 213:
		return 2, val - 170
	default:
		return 3, val - 255
	}
}

// diffusePlane runs one scanline of serpentine 4-level Floyd-Steinberg error diffusion
// on a single ink plane and packs the 2bpp result MSB-first into dst.
// Returns true if any non-zero droplet was emitted on this scanline.
func (h *halftoneState) diffusePlane(plane int, ink []uint8, dst []byte) bool {
	clear(dst)
	cur := h.curErr[plane]
	nxt := h.nextErr[plane]
	clear(nxt)

	w := h.width
	if len(ink) < w {
		w = len(ink)
	}
	serpentine := (h.row & 1) == 1
	anyInk := false

	if !serpentine {
		for x := 0; x < w; x++ {
			in := ink[x]
			if in == 0 {
				// Keep exact-white pixels 100% clean (no stray halo dots in margins or around text).
				continue
			}
			v := int(h.inkLUT[in]) + int(cur[x+1])
			lvl, err := quantize2BPP(v)
			if lvl != 0 {
				dst[x>>2] |= lvl << uint(6-2*(x&3))
				anyInk = true
			}
			// Clamp error to avoid overshoot trails across sharp transitions.
			if err > 127 {
				err = 127
			} else if err < -127 {
				err = -127
			}
			e7 := (err * 7) >> 4
			e3 := (err * 3) >> 4
			e5 := (err * 5) >> 4
			e1 := err - e7 - e3 - e5
			cur[x+2] += int16(e7)
			nxt[x] += int16(e3)
			nxt[x+1] += int16(e5)
			nxt[x+2] += int16(e1)
		}
	} else {
		for x := w - 1; x >= 0; x-- {
			in := ink[x]
			if in == 0 {
				continue
			}
			v := int(h.inkLUT[in]) + int(cur[x+1])
			lvl, err := quantize2BPP(v)
			if lvl != 0 {
				dst[x>>2] |= lvl << uint(6-2*(x&3))
				anyInk = true
			}
			if err > 127 {
				err = 127
			} else if err < -127 {
				err = -127
			}
			e7 := (err * 7) >> 4
			e3 := (err * 3) >> 4
			e5 := (err * 5) >> 4
			e1 := err - e7 - e3 - e5
			cur[x] += int16(e7)
			nxt[x+2] += int16(e3)
			nxt[x+1] += int16(e5)
			nxt[x] += int16(e1)
		}
	}

	h.curErr[plane], h.nextErr[plane] = nxt, cur
	return anyInk
}

// ProcessRGBRow converts one sRGB scanline (3*width bytes) into packed 2bpp plane buffers.
// For Mono mode, only packed[0] (K) is written; for Color mode, packed[0..3] (C, M, Y, K).
// Returns a 4-bit mask indicating which planes had at least one non-zero droplet.
func (h *halftoneState) ProcessRGBRow(rgb []byte, color bool, inkScratch [4][]uint8, packed [4][]byte) uint8 {
	w := h.width
	pixels := len(rgb) / 3
	if pixels > w {
		pixels = w
	}

	var nonEmptyMask uint8
	if !color {
		kBuf := inkScratch[0]
		clear(kBuf)
		allWhite := true
		for x := 0; x < pixels; x++ {
			o := x * 3
			k := rgbToGrayInk(rgb[o], rgb[o+1], rgb[o+2])
			kBuf[x] = k
			if k != 0 {
				allWhite = false
			}
		}
		if allWhite {
			clear(h.curErr[0])
			clear(h.nextErr[0])
			clear(packed[0])
		} else if h.diffusePlane(0, kBuf, packed[0]) {
			nonEmptyMask |= 1 << 0
		}
	} else {
		for p := 0; p < 4; p++ {
			clear(inkScratch[p])
		}
		var planeHasInput [4]bool
		for x := 0; x < pixels; x++ {
			o := x * 3
			c, m, y, k := rgbToCMYK(rgb[o], rgb[o+1], rgb[o+2])
			if c != 0 {
				inkScratch[PlaneC][x] = c
				planeHasInput[PlaneC] = true
			}
			if m != 0 {
				inkScratch[PlaneM][x] = m
				planeHasInput[PlaneM] = true
			}
			if y != 0 {
				inkScratch[PlaneY][x] = y
				planeHasInput[PlaneY] = true
			}
			if k != 0 {
				inkScratch[PlaneK][x] = k
				planeHasInput[PlaneK] = true
			}
		}
		for p := 0; p < 4; p++ {
			if !planeHasInput[p] {
				clear(h.curErr[p])
				clear(h.nextErr[p])
				clear(packed[p])
				continue
			}
			if h.diffusePlane(p, inkScratch[p], packed[p]) {
				nonEmptyMask |= 1 << uint(p)
			}
		}
	}

	h.row++
	return nonEmptyMask
}

// ProcessGrayRow converts an 8-bit grayscale scanline (0=black, 255=white) onto the given plane.
func (h *halftoneState) ProcessGrayRow(plane int, gray []byte, inkScratch []uint8, packed []byte) bool {
	w := h.width
	pixels := len(gray)
	if pixels > w {
		pixels = w
	}
	clear(inkScratch)
	allWhite := true
	for x := 0; x < pixels; x++ {
		k := 255 - gray[x]
		inkScratch[x] = k
		if k != 0 {
			allWhite = false
		}
	}
	var anyInk bool
	if allWhite {
		clear(h.curErr[plane])
		clear(h.nextErr[plane])
		clear(packed)
	} else {
		anyInk = h.diffusePlane(plane, inkScratch, packed)
	}
	h.row++
	return anyInk
}
