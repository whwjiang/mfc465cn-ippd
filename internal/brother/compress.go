package brother

// CompressM06 compresses a raster scanline using Brother's M=0x06 opcode stream.
//
// Only the exact opcode subset produced by the Brother reference driver is emitted:
//   - Literal run:  op = cnt-1 (0x00..0x7F), followed by cnt bytes (1..128)
//   - 1-byte repeat: op = 0x80 | ((rep-1)<<2) | 0, followed by 1 byte (rep 1..32)
//   - 2-byte repeat: op = 0x80 | ((rep-1)<<2) | 1, followed by 2 bytes (rep 1..32)
//   - 4-byte repeat: op = 0x80 | ((rep-1)<<2) | 3, followed by 4 bytes (rep 1..32)
func CompressM06(src []byte) []byte {
	n := len(src)
	if n == 0 {
		return nil
	}
	// Worst-case expansion is ~1% (1 header byte per 128 literals).
	out := make([]byte, 0, n/2+16)

	litStart := 0
	flushLit := func(end int) {
		for litStart < end {
			chunk := end - litStart
			if chunk > 128 {
				chunk = 128
			}
			out = append(out, byte(chunk-1))
			out = append(out, src[litStart:litStart+chunk]...)
			litStart += chunk
		}
	}

	i := 0
	for i < n {
		// 1. Check 1-byte run (most common: zeros or solid ink bytes).
		run1 := 1
		b0 := src[i]
		for i+run1 < n && src[i+run1] == b0 {
			run1++
		}
		if run1 >= 3 {
			flushLit(i)
			rem := run1
			for rem >= 8 {
				// Emit 4-byte repeats (up to 32*4 = 128 bytes in 5 output bytes).
				reps := rem / 4
				if reps > 32 {
					reps = 32
				}
				out = append(out, byte(0x83|((reps-1)<<2)), b0, b0, b0, b0)
				rem -= reps * 4
			}
			if rem >= 4 {
				// Emit 2-byte repeat (2..3 reps = 4..6 bytes in 3 output bytes).
				reps := rem / 2
				out = append(out, byte(0x81|((reps-1)<<2)), b0, b0)
				rem -= reps * 2
			}
			if rem > 0 {
				// Remaining 1..3 bytes: use 1-byte repeat (2 bytes) for 2..3, or literal for 1.
				if rem >= 2 {
					out = append(out, byte(0x80|((rem-1)<<2)), b0)
				} else {
					out = append(out, 0x00, b0)
				}
			}
			i += run1
			litStart = i
			continue
		}

		// 2. Check 4-byte repeating pattern (e.g. dithered/checkerboard 16-pixel pattern).
		if i+8 <= n &&
			src[i] == src[i+4] && src[i+1] == src[i+5] &&
			src[i+2] == src[i+6] && src[i+3] == src[i+7] {
			reps := 2
			for i+(reps+1)*4 <= n &&
				src[i] == src[i+reps*4] && src[i+1] == src[i+reps*4+1] &&
				src[i+2] == src[i+reps*4+2] && src[i+3] == src[i+reps*4+3] {
				reps++
			}
			flushLit(i)
			rem := reps
			for rem > 0 {
				chunk := rem
				if chunk > 32 {
					chunk = 32
				}
				out = append(out, byte(0x83|((chunk-1)<<2)), src[i], src[i+1], src[i+2], src[i+3])
				rem -= chunk
			}
			i += reps * 4
			litStart = i
			continue
		}

		// 3. Check 2-byte repeating pattern (>= 3 reps = 6+ bytes -> 3 output bytes).
		if i+6 <= n &&
			src[i] == src[i+2] && src[i+1] == src[i+3] &&
			src[i] == src[i+4] && src[i+1] == src[i+5] {
			reps := 3
			for i+(reps+1)*2 <= n &&
				src[i] == src[i+reps*2] && src[i+1] == src[i+reps*2+1] {
				reps++
			}
			flushLit(i)
			rem := reps
			for rem > 0 {
				chunk := rem
				if chunk > 32 {
					chunk = 32
				}
				out = append(out, byte(0x81|((chunk-1)<<2)), src[i], src[i+1])
				rem -= chunk
			}
			i += reps * 2
			litStart = i
			continue
		}

		i++
	}
	flushLit(n)
	return out
}
