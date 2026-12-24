package raster

import (
	"bytes"
	"encoding/binary"
	"io"
	"os/exec"
	"testing"
)

func TestDecodeURFWithEOLWhiteFill(t *testing.T) {
	// Synthetic 8x3 sRGB URF page:
	// row 0: repeat 2x white (0x80 EOL fill) -> rows 0..1 all white
	// row 2: 2 black px, 2 literal (red, blue), then 0x80 EOL white fill -> 4 white px
	var buf bytes.Buffer
	buf.WriteString("UNIRAST\x00")
	_ = binary.Write(&buf, binary.BigEndian, uint32(1))
	var hdr [32]byte
	hdr[0] = 24 // bpp
	hdr[1] = 1  // sRGB
	binary.BigEndian.PutUint32(hdr[12:16], 8)
	binary.BigEndian.PutUint32(hdr[16:20], 3)
	binary.BigEndian.PutUint32(hdr[20:24], 300)
	buf.Write(hdr[:])

	// Row 0..1: lineRepeat=1 (2 lines), 0x80 (fill white)
	buf.Write([]byte{0x01, 0x80})
	// Row 2: lineRepeat=0 (1 line), repeat 2x black (0x01, 0,0,0), literal 2px (0xFF, 255,0,0, 0,0,255), 0x80 EOL white
	buf.Write([]byte{0x00, 0x01, 0, 0, 0, 0xFF, 255, 0, 0, 0, 0, 255, 0x80})

	r, err := NewReader(&buf)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if r.Format() != FormatURF {
		t.Fatalf("format=%v, want URF", r.Format())
	}
	ph, err := r.NextPage()
	if err != nil {
		t.Fatalf("NextPage: %v", err)
	}
	if ph.Width != 8 || ph.Height != 3 || ph.XResDPI != 300 || !ph.IsColor() {
		t.Fatalf("unexpected header: %+v", ph)
	}

	row := make([]byte, ph.Width*3)
	// Rows 0 and 1 must be all white.
	for y := 0; y < 2; y++ {
		if err := r.ReadRGBRow(row); err != nil {
			t.Fatalf("row %d: %v", y, err)
		}
		for i, b := range row {
			if b != 255 {
				t.Fatalf("row %d byte %d = %d, want 255", y, i, b)
			}
		}
	}
	// Row 2: [black, black, red, blue, white, white, white, white]
	if err := r.ReadRGBRow(row); err != nil {
		t.Fatalf("row 2: %v", err)
	}
	wantRow2 := []byte{
		0, 0, 0, 0, 0, 0,
		255, 0, 0, 0, 0, 255,
		255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255,
	}
	if !bytes.Equal(row, wantRow2) {
		t.Fatalf("row 2 mismatch:\ngot  %v\nwant %v", row, wantRow2)
	}
	if _, err := r.NextPage(); err != io.EOF {
		t.Fatalf("expected EOF after page 1, got %v", err)
	}
}

func TestDecodeGhostscriptPWGAndURF(t *testing.T) {
	if _, err := exec.LookPath("gs"); err != nil {
		t.Skip("gs not installed")
	}

	// 2-page 10x4 PostScript document with known colors on page 1 and solid blue on page 2.
	ps := `%!PS-Adobe-3.0
<</PageSize [72 28.8]>> setpagedevice
0 0 0 setrgbcolor     0 0 14.4 14.4 rectfill
1 0 0 setrgbcolor    14.4 0 7.2 14.4 rectfill
0 1 0 setrgbcolor    21.6 0 7.2 14.4 rectfill
0 0 1 setrgbcolor    28.8 0 7.2 14.4 rectfill
1 1 0 setrgbcolor    36.0 0 7.2 14.4 rectfill
showpage
<</PageSize [72 28.8]>> setpagedevice
0 0 1 setrgbcolor 0 0 72 28.8 rectfill
showpage
`
	cases := []struct {
		name     string
		device   string
		extra    []string
		wantFmt  Format
		wantCol  bool
	}{
		{"pwg_srgb", "pwgraster", []string{"-r10", "-dcupsColorSpace=19", "-dcupsBitsPerColor=8"}, FormatPWG, true},
		{"pwg_sgray", "pwgraster", []string{"-r10", "-dcupsColorSpace=18", "-dcupsBitsPerColor=8"}, FormatPWG, false},
		{"pwg_1bpp_k", "pwgraster", []string{"-r10", "-dcupsColorSpace=3", "-dcupsBitsPerColor=1"}, FormatPWG, false},
		{"urf_srgb", "appleraster", []string{"-r10", "-dcupsColorSpace=19", "-dcupsBitsPerColor=8"}, FormatURF, true},
		{"urf_sgray", "appleraster", []string{"-r10", "-dcupsColorSpace=18", "-dcupsBitsPerColor=8"}, FormatURF, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-q", "-dNOPAUSE", "-dBATCH", "-sDEVICE=" + tc.device}, tc.extra...)
			args = append(args, "-sOutputFile=-", "-")
			cmd := exec.Command("gs", args...)
			cmd.Stdin = bytes.NewBufferString(ps)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("gs %s failed: %v", tc.device, err)
			}

			r, err := NewReader(bytes.NewReader(out))
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if r.Format() != tc.wantFmt {
				t.Fatalf("format=%v, want %v", r.Format(), tc.wantFmt)
			}

			// Page 1
			p1, err := r.NextPage()
			if err != nil {
				t.Fatalf("page 1 header: %v", err)
			}
			if p1.Width != 10 || p1.Height != 4 || p1.IsColor() != tc.wantCol {
				t.Fatalf("p1 header unexpected: %+v", p1)
			}
			rows1 := make([][]byte, p1.Height)
			for y := 0; y < p1.Height; y++ {
				rows1[y] = make([]byte, p1.Width*3)
				if err := r.ReadRGBRow(rows1[y]); err != nil {
					t.Fatalf("p1 row %d: %v", y, err)
				}
			}
			// Top row (y=0) must be white; bottom row (y=3) px 0 must be black.
			if rows1[0][0] != 255 || rows1[0][1] != 255 || rows1[0][2] != 255 {
				t.Fatalf("p1(0,0) = %v, want white", rows1[0][:3])
			}
			if rows1[3][0] != 0 || rows1[3][1] != 0 || rows1[3][2] != 0 {
				t.Fatalf("p1(0,3) = %v, want black", rows1[3][:3])
			}
			if tc.wantCol {
				// px 2 on row 3 is pure red (255, 0, 0).
				if rows1[3][6] != 255 || rows1[3][7] != 0 || rows1[3][8] != 0 {
					t.Fatalf("p1(2,3) = %v, want red (255,0,0)", rows1[3][6:9])
				}
			}

			// Page 2 (solid blue)
			p2, err := r.NextPage()
			if err != nil {
				t.Fatalf("page 2 header: %v", err)
			}
			row2 := make([]byte, p2.Width*3)
			if err := r.ReadRGBRow(row2); err != nil {
				t.Fatalf("p2 row 0: %v", err)
			}
			if tc.wantCol && (row2[0] != 0 || row2[1] != 0 || row2[2] != 255) {
				t.Fatalf("p2(0,0) = %v, want blue (0,0,255)", row2[:3])
			}
			// NextPage should drain remaining rows of p2 and return io.EOF.
			if _, err := r.NextPage(); err != io.EOF {
				t.Fatalf("expected EOF after 2 pages, got %v", err)
			}
		})
	}
}
