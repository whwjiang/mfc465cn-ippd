package brother

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCompressM06RoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"len1", []byte{0x42}},
		{"len2_diff", []byte{0x42, 0x43}},
		{"len2_same", []byte{0xAA, 0xAA}},
		{"len3_same", []byte{0xFF, 0xFF, 0xFF}},
		{"len7_same", bytes.Repeat([]byte{0x55}, 7)},
		{"len8_same", bytes.Repeat([]byte{0x55}, 8)},
		{"all_zero_1216", make([]byte, 1216)},
		{"all_ff_1180", bytes.Repeat([]byte{0xFF}, 1180)},
		{"pat2_repeat", bytes.Repeat([]byte{0xCC, 0x33}, 300)},
		{"pat4_repeat", bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 250)},
		{"long_literal_300", func() []byte {
			b := make([]byte, 300)
			for i := range b {
				b[i] = byte(i*37 + 13)
			}
			return b
		}()},
		{"mixed_1216", func() []byte {
			b := make([]byte, 1216)
			for i := 100; i < 200; i++ {
				b[i] = 0xFF
			}
			for i := 300; i < 450; i++ {
				b[i] = byte(rng.Intn(256))
			}
			for i := 600; i < 720; i += 2 {
				b[i], b[i+1] = 0xAA, 0x55
			}
			for i := 900; i < 1028; i += 4 {
				b[i], b[i+1], b[i+2], b[i+3] = 1, 2, 3, 4
			}
			return b
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comp := CompressM06(tc.data)
			// Verify only oracle-supported opcodes are emitted (no patLen==3).
			for i := 0; i < len(comp); {
				op := comp[i]
				i++
				if op < 0x80 {
					i += int(op) + 1
				} else {
					patLen := int(op&0x03) + 1
					if patLen == 3 {
						t.Fatalf("unexpected patLen=3 opcode %#02x", op)
					}
					i += patLen
				}
			}
			got, err := DecompressM06(comp, len(tc.data))
			if err != nil {
				t.Fatalf("DecompressM06 failed: %v", err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("round-trip mismatch (len got=%d want=%d)", len(got), len(tc.data))
			}
		})
	}
}

func TestInterlaceBijection(t *testing.T) {
	for _, paper := range []PaperSpec{PaperLetter, PaperA4} {
		seenK := make(map[[2]int]int, paper.Height)
		seenCMY := make(map[[2]int]int, paper.Height)
		totalPasses := paper.TotalPasses()

		for y := 0; y < paper.Height; y++ {
			pk, nk := interlaceSlotK(y)
			if pk < 1 || pk > totalPasses {
				t.Fatalf("%s K y=%d: pass=%d out of [1..%d]", paper.Name, y, pk, totalPasses)
			}
			if nk < 0 || nk >= NormalNozzleCount {
				t.Fatalf("%s K y=%d: noz=%d out of [0..92]", paper.Name, y, nk)
			}
			gotY := pk*NormalNozzleCount - NormalPassSpan + NormalNozzlePitch*nk + 3
			if gotY != y {
				t.Fatalf("%s K y=%d: inverse gave %d (pass=%d noz=%d)", paper.Name, y, gotY, pk, nk)
			}
			if prev, dup := seenK[[2]int{pk, nk}]; dup {
				t.Fatalf("%s K collision at (pass=%d, noz=%d) between y=%d and y=%d", paper.Name, pk, nk, prev, y)
			}
			seenK[[2]int{pk, nk}] = y

			pc, nc := interlaceSlotCMY(y)
			if pc < 1 || pc > totalPasses {
				t.Fatalf("%s CMY y=%d: pass=%d out of [1..%d]", paper.Name, y, pc, totalPasses)
			}
			if nc < 0 || nc >= NormalNozzleCount {
				t.Fatalf("%s CMY y=%d: noz=%d out of [0..92]", paper.Name, y, nc)
			}
			gotYC := pc*NormalNozzleCount - NormalPassSpan + NormalNozzlePitch*nc + 1
			if gotYC != y {
				t.Fatalf("%s CMY y=%d: inverse gave %d (pass=%d noz=%d)", paper.Name, y, gotYC, pc, nc)
			}
			if prev, dup := seenCMY[[2]int{pc, nc}]; dup {
				t.Fatalf("%s CMY collision at (pass=%d, noz=%d) between y=%d and y=%d", paper.Name, pc, nc, prev, y)
			}
			seenCMY[[2]int{pc, nc}] = y
		}
	}
}

func makeWhite(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	return img
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

func TestEncoderRoundTripFixtures(t *testing.T) {
	t.Run("blank_pages", func(t *testing.T) {
		for _, paper := range []PaperSpec{PaperLetter, PaperA4} {
			for _, isColor := range []bool{false, true} {
				var buf bytes.Buffer
				enc := NewJobEncoder(&buf)
				opts := JobOptions{Paper: paper, Color: isColor, BiDir: true}
				if err := enc.EncodeImage(opts, makeWhite(16, 16)); err != nil {
					t.Fatal(err)
				}
				if err := enc.Close(); err != nil {
					t.Fatal(err)
				}
				job, err := DecodeBytes(buf.Bytes())
				if err != nil {
					t.Fatalf("DecodeBytes failed: %v", err)
				}
				if job.LeadingZeros != PreambleNullBytes {
					t.Fatalf("zeros=%d, want %d", job.LeadingZeros, PreambleNullBytes)
				}
				if len(job.Pages) != 1 {
					t.Fatalf("pages=%d, want 1", len(job.Pages))
				}
				pg := job.Pages[0]
				if pg.BandCount != 0 || pg.NonEmptyLines != 0 {
					t.Fatalf("blank page had bands=%d lines=%d", pg.BandCount, pg.NonEmptyLines)
				}
				if pg.FeedCount != paper.TotalPasses() {
					t.Fatalf("%s feeds=%d, want %d", paper.Name, pg.FeedCount, paper.TotalPasses())
				}
			}
		}
	})

	t.Run("patterns_exact_pixels", func(t *testing.T) {
		img := makeWhite(1000, 1000)
		black := color.RGBA{0, 0, 0, 255}
		// 8x8 block at (600,600)
		fillRect(img, 600, 600, 607, 607, black)
		// 1px checkerboard at x=[600..663], y=[700..763]
		for y := 700; y <= 763; y++ {
			for x := 600; x <= 663; x++ {
				if (x+y)%2 == 0 {
					img.SetRGBA(x, y, black)
				}
			}
		}
		// 1px horizontal stripes at x=[600..727], y=[800..863]
		for y := 800; y <= 863; y += 2 {
			fillRect(img, 600, y, 727, y, black)
		}
		// 1px vertical stripes at x=[800..863], y=[800..863]
		for x := 800; x <= 863; x += 2 {
			fillRect(img, x, 800, x, 863, black)
		}

		var buf bytes.Buffer
		enc := NewJobEncoder(&buf)
		opts := JobOptions{Paper: PaperLetter, Color: false, BiDir: true}
		if err := enc.EncodeImage(opts, img); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		job, err := DecodeBytes(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		pg := job.Pages[0]
		minX, minY, maxX, maxY, ok := pg.BoundingBox(PlaneK)
		if !ok || minX != 600 || minY != 600 || maxX != 862 || maxY != 863 {
			t.Fatalf("bbox=(%d,%d)-(%d,%d) ok=%v, want (600,600)-(862,863)", minX, minY, maxX, maxY, ok)
		}
		// Every single pixel in the 1px checkerboard must be exact (level 3 on black, 0 on white).
		for y := 700; y <= 763; y++ {
			for x := 600; x <= 663; x++ {
				got := pg.Planes[PlaneK][y*pg.Width+x]
				want := uint8(0)
				if (x+y)%2 == 0 {
					want = 3
				}
				if got != want {
					t.Fatalf("checkerboard mismatch at (%d,%d): got %d, want %d", x, y, got, want)
				}
			}
		}
	})

	t.Run("color_bars_plane_separation", func(t *testing.T) {
		img := makeWhite(2000, 2200)
		bars := []struct {
			name string
			y0   int
			c    color.RGBA
			want [4]bool // C, M, Y, K expected non-zero
		}{
			{"C", 200, color.RGBA{0, 255, 255, 255}, [4]bool{true, false, false, false}},
			{"M", 420, color.RGBA{255, 0, 255, 255}, [4]bool{false, true, false, false}},
			{"Y", 640, color.RGBA{255, 255, 0, 255}, [4]bool{false, false, true, false}},
			{"R", 860, color.RGBA{255, 0, 0, 255}, [4]bool{false, true, true, false}},
			{"G", 1080, color.RGBA{0, 255, 0, 255}, [4]bool{true, false, true, false}},
			{"B", 1300, color.RGBA{0, 0, 255, 255}, [4]bool{true, true, false, false}},
			{"K", 1520, color.RGBA{0, 0, 0, 255}, [4]bool{false, false, false, true}},
			{"Gray50", 1740, color.RGBA{128, 128, 128, 255}, [4]bool{false, false, false, true}},
		}
		for _, b := range bars {
			fillRect(img, 300, b.y0, 1799, b.y0+149, b.c)
		}

		var buf bytes.Buffer
		enc := NewJobEncoder(&buf)
		opts := JobOptions{Paper: PaperLetter, Color: true, BiDir: true}
		if err := enc.EncodeImage(opts, img); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		job, err := DecodeBytes(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		pg := job.Pages[0]
		for _, b := range bars {
			for pl := 0; pl < 4; pl++ {
				nz := 0
				if pg.Planes[pl] != nil {
					for y := b.y0; y <= b.y0+149; y++ {
						for x := 300; x <= 1799; x++ {
							if pg.Planes[pl][y*pg.Width+x] != 0 {
								nz++
							}
						}
					}
				}
				if b.want[pl] && nz == 0 {
					t.Errorf("bar %s plane %s: expected ink, got 0", b.name, PlaneName(pl))
				}
				if !b.want[pl] && nz != 0 {
					t.Errorf("bar %s plane %s: expected 0 ink, got %d", b.name, PlaneName(pl), nz)
				}
			}
		}
	})
}

// TestDifferentialAgainstOracle compares our clean-room Go encoder's wire framing and
// decoded raster geometry directly against Brother's 32-bit brmfc465cnfilter oracle.
func TestDifferentialAgainstOracle(t *testing.T) {
	var oracleScript, filterBin string
	for _, rel := range []string{"../..", "../../.."} {
		root, err := filepath.Abs(rel)
		if err != nil {
			continue
		}
		candScript := filepath.Join(root, "scripts", "run-oracle.sh")
		candBin := filepath.Join(root, "drivers", "extracted", "lpr", "usr", "local", "Brother", "Printer", "mfc465cn", "lpd", "brmfc465cnfilter")
		if _, err1 := os.Stat(candScript); err1 == nil {
			if _, err2 := os.Stat(candBin); err2 == nil {
				oracleScript, filterBin = candScript, candBin
				break
			}
		}
	}
	if oracleScript == "" || filterBin == "" {
		t.Skip("32-bit oracle binary or wrapper script not present; skipping differential test")
	}

	rect := makeWhite(1400, 1000)
	fillRect(rect, 600, 600, 1199, 899, color.RGBA{0, 0, 0, 255})

	blueRect := makeWhite(1400, 1000)
	fillRect(blueRect, 300, 300, 899, 599, color.RGBA{0, 0, 255, 255})

	colorBars := makeWhite(2000, 1800)
	fillRect(colorBars, 300, 200, 1799, 349, color.RGBA{0, 255, 255, 255})
	fillRect(colorBars, 300, 500, 1799, 649, color.RGBA{255, 0, 255, 255})
	fillRect(colorBars, 300, 800, 1799, 949, color.RGBA{255, 255, 0, 255})
	fillRect(colorBars, 300, 1100, 1799, 1249, color.RGBA{0, 0, 0, 255})

	cases := []struct {
		name  string
		paper PaperSpec
		color bool
		pages []*image.RGBA
	}{
		{"blank_mono_Letter", PaperLetter, false, []*image.RGBA{makeWhite(16, 16)}},
		{"blank_color_A4", PaperA4, true, []*image.RGBA{makeWhite(16, 16)}},
		{"black_rect_mono_Letter", PaperLetter, false, []*image.RGBA{rect}},
		{"black_rect_color_Letter", PaperLetter, true, []*image.RGBA{rect}},
		{"black_rect_mono_A4", PaperA4, false, []*image.RGBA{rect}},
		{"color_bars_Letter", PaperLetter, true, []*image.RGBA{colorBars}},
		{"twopage_mono_Letter", PaperLetter, false, []*image.RGBA{rect, blueRect}},
		{"twopage_color_Letter", PaperLetter, true, []*image.RGBA{rect, blueRect}},
	}

	tmpDir := t.TempDir()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Save PNG page inputs and run 32-bit oracle.
			var pngPaths []string
			for i, im := range tc.pages {
				p := filepath.Join(tmpDir, tc.name+"_p"+string(rune('0'+i))+".png")
				f, err := os.Create(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := png.Encode(f, im); err != nil {
					f.Close()
					t.Fatal(err)
				}
				f.Close()
				pngPaths = append(pngPaths, p)
			}

			modeFlag := "mono"
			if tc.color {
				modeFlag = "color"
			}
			oraclePRN := filepath.Join(tmpDir, tc.name+"_oracle.prn")
			args := append([]string{"--mode", modeFlag, "--paper", tc.paper.Name, "-o", oraclePRN}, pngPaths...)
			cmd := exec.Command(oracleScript, args...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("run-oracle.sh failed: %v\n%s", err, out)
			}
			oracleBytes, err := os.ReadFile(oraclePRN)
			if err != nil {
				t.Fatal(err)
			}
			oracleJob, err := DecodeBytes(oracleBytes)
			if err != nil {
				t.Fatalf("decode oracle .prn: %v", err)
			}

			// 2. Run clean-room Go encoder on the exact same pages.
			var goBuf bytes.Buffer
			enc := NewJobEncoder(&goBuf)
			opts := JobOptions{Paper: tc.paper, Color: tc.color, BiDir: true}
			for _, im := range tc.pages {
				if err := enc.EncodeImage(opts, im); err != nil {
					t.Fatalf("Go EncodeImage: %v", err)
				}
			}
			if err := enc.Close(); err != nil {
				t.Fatalf("Go Close: %v", err)
			}
			goJob, err := DecodeBytes(goBuf.Bytes())
			if err != nil {
				t.Fatalf("decode Go .prn: %v", err)
			}

			// 3. Assert structural & geometric equivalence!
			if goJob.LeadingZeros != oracleJob.LeadingZeros {
				t.Errorf("LeadingZeros: go=%d oracle=%d", goJob.LeadingZeros, oracleJob.LeadingZeros)
			}
			if len(goJob.Pages) != len(oracleJob.Pages) {
				t.Fatalf("Pages: go=%d oracle=%d", len(goJob.Pages), len(oracleJob.Pages))
			}

			for i := range goJob.Pages {
				gp := goJob.Pages[i]
				op := oracleJob.Pages[i]
				if gp.ResX != op.ResX || gp.ResY != op.ResY {
					t.Errorf("p%d Res: go=(%#x,%#x) oracle=(%#x,%#x)", i+1, gp.ResX, gp.ResY, op.ResX, op.ResY)
				}
				if gp.InkMode != op.InkMode {
					t.Errorf("p%d InkMode: go=%#x oracle=%#x", i+1, gp.InkMode, op.InkMode)
				}
				if gp.Compression != op.Compression {
					t.Errorf("p%d Compression: go=%#x oracle=%#x", i+1, gp.Compression, op.Compression)
				}
				if gp.BiDir != op.BiDir {
					t.Errorf("p%d BiDir: go=%v oracle=%v", i+1, gp.BiDir, op.BiDir)
				}
				if gp.Thickness != op.Thickness || gp.Media != op.Media {
					t.Errorf("p%d N: go=(%#x,%#x) oracle=(%#x,%#x)", i+1, gp.Thickness, gp.Media, op.Thickness, op.Media)
				}
				if gp.NozzleStart != op.NozzleStart || gp.NozzleCount != op.NozzleCount {
					t.Errorf("p%d P: go=(%d,%d) oracle=(%d,%d)", i+1, gp.NozzleStart, gp.NozzleCount, op.NozzleStart, op.NozzleCount)
				}
				if gp.Tray != op.Tray || gp.PaperCode != op.PaperCode {
					t.Errorf("p%d Tray/Paper: go=(%#x,%#x) oracle=(%#x,%#x)", i+1, gp.Tray, gp.PaperCode, op.Tray, op.PaperCode)
				}
				if gp.MarginLeft != op.MarginLeft || gp.MarginRight != op.MarginRight ||
					gp.MarginTop != op.MarginTop || gp.MarginBottom != op.MarginBottom {
					t.Errorf("p%d Margins: go=(%d,%d,%d,%d) oracle=(%d,%d,%d,%d)",
						i+1, gp.MarginLeft, gp.MarginRight, gp.MarginTop, gp.MarginBottom,
						op.MarginLeft, op.MarginRight, op.MarginTop, op.MarginBottom)
				}
				if gp.WidthBytes != op.WidthBytes {
					t.Errorf("p%d WidthBytes: go=%d oracle=%d", i+1, gp.WidthBytes, op.WidthBytes)
				}
				if gp.FeedCount != op.FeedCount || gp.TotalFeed24k != op.TotalFeed24k {
					t.Errorf("p%d Feeds: go=(%d,%d) oracle=(%d,%d)", i+1, gp.FeedCount, gp.TotalFeed24k, op.FeedCount, op.TotalFeed24k)
				}
				if gp.BandCount != op.BandCount {
					t.Errorf("p%d BandCount: go=%d oracle=%d", i+1, gp.BandCount, op.BandCount)
				}

				gMinX, gMinY, gMaxX, gMaxY, gOk := gp.BoundingBox(-1)
				oMinX, oMinY, oMaxX, oMaxY, oOk := op.BoundingBox(-1)
				if gOk != oOk || gMinX != oMinX || gMinY != oMinY || gMaxX != oMaxX || gMaxY != oMaxY {
					t.Errorf("p%d overall bbox: go=(%d,%d)-(%d,%d) ok=%v | oracle=(%d,%d)-(%d,%d) ok=%v",
						i+1, gMinX, gMinY, gMaxX, gMaxY, gOk, oMinX, oMinY, oMaxX, oMaxY, oOk)
				}
			}
			t.Logf("%s: go=%d bytes vs oracle=%d bytes (all headers, feeds, bands, bboxes exact match!)",
				tc.name, goBuf.Len(), len(oracleBytes))
		})
	}
}
