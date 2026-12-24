package scan

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"net"
	"strings"
	"testing"
)

func TestDecompressPackBits(t *testing.T) {
	// literal 3 bytes [10,20,30], no-op 0x80, repeat 0xAA x4 (257-253=4 -> 0xFD)
	src := []byte{0x02, 10, 20, 30, 0x80, 0xFD, 0xAA}
	got := DecompressPackBits(src, 7)
	want := []byte{10, 20, 30, 0xAA, 0xAA, 0xAA, 0xAA}
	if string(got) != string(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBrscan2MockColorAndGray(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Mock MFC-465CN TCP 54921 scanner server.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleMockBrscan2(c)
		}
	}()

	client := NewBrscan2Client(ln.Addr().String())

	// 1. Color (CGRAY YCbCr Cr/Y/Cb) scan
	pages, err := client.Scan(context.Background(), Request{DPI: 200, Mode: ModeColor})
	if err != nil {
		t.Fatalf("color scan failed: %v", err)
	}
	if len(pages) != 1 {
		t.Fatalf("color pages=%d, want 1", len(pages))
	}
	rgba, ok := pages[0].(*image.RGBA)
	if !ok {
		t.Fatalf("expected *image.RGBA, got %T", pages[0])
	}
	if rgba.Bounds().Dx() != 8 || rgba.Bounds().Dy() != 4 {
		t.Fatalf("dims=%v, want 8x4", rgba.Bounds())
	}
	// Pixel (0,0) encoded as pure red (R=255, G=0, B=0) in Cr/Y/Cb.
	p0 := rgba.RGBAAt(0, 0)
	if p0.R < 245 || p0.G > 10 || p0.B > 10 {
		t.Fatalf("red pixel decoded as %+v", p0)
	}

	// 2. Grayscale (GRAY64 RLENGTH PackBits) scan
	gpages, err := client.Scan(context.Background(), Request{DPI: 200, Mode: ModeGray})
	if err != nil {
		t.Fatalf("gray scan failed: %v", err)
	}
	if len(gpages) != 1 {
		t.Fatalf("gray pages=%d, want 1", len(gpages))
	}
	gray, ok := gpages[0].(*image.Gray)
	if !ok {
		t.Fatalf("expected *image.Gray, got %T", gpages[0])
	}
	if gray.GrayAt(0, 0).Y != 0x80 || gray.GrayAt(7, 3).Y != 0x80 {
		t.Fatalf("gray pixel mismatch: %+v", gray.GrayAt(0, 0))
	}
}

func handleMockBrscan2(c net.Conn) {
	defer c.Close()
	_, _ = c.Write([]byte("+OK 200 : Ready to use\r\n"))
	br := bufio.NewReader(c)

	var mode string
	for {
		cmd, err := br.ReadString(0x80)
		if err != nil {
			return
		}
		if strings.HasPrefix(cmd, "\x1bI") {
			// Reply: 2-byte header + CSV for 8x4 px @ 200 DPI
			csv := "200,200,1,2159,8,2970,4\x00"
			_, _ = c.Write([]byte{0x00, byte(len(csv))})
			_, _ = c.Write([]byte(csv))
		} else if strings.HasPrefix(cmd, "\x1bX") {
			if strings.Contains(cmd, "M=GRAY64") {
				mode = ModeGray
			} else if strings.Contains(cmd, "M=CGRAY") {
				mode = ModeColor
			}
			writePkt := func(hdr byte, body []byte) {
				var h [3]byte
				h[0] = hdr
				binary.LittleEndian.PutUint16(h[1:3], uint16(len(body)))
				_, _ = c.Write(h[:])
				_, _ = c.Write(body)
			}

			if mode == ModeColor {
				// Pure red (R=255, G=0, B=0) -> Y=76, Cb=85, Cr=255.
				// Model Type 12 sends (Cr, Y, Cb) packets per line.
				crLine := []byte{255, 255, 255, 255, 255, 255, 255, 255}
				yLine := []byte{76, 76, 76, 76, 76, 76, 76, 76}
				cbLine := []byte{85, 85, 85, 85, 85, 85, 85, 85}
				for y := 0; y < 4; y++ {
					_, _ = c.Write([]byte{0x00}) // keepalive byte test
					writePkt(0x64, crLine)
					writePkt(0x68, yLine)
					writePkt(0x6C, cbLine)
				}
				_, _ = c.Write([]byte{0x81})
			} else {
				// RLENGTH PackBits compressed 8 bytes of 0x80: 0xF9 (257-249=8), 0x80
				for y := 0; y < 4; y++ {
					writePkt(0x42, []byte{0xF9, 0x80})
				}
				_, _ = c.Write([]byte{0x81})
			}
		} else if strings.HasPrefix(cmd, "\x1bQ") {
			return
		} else {
			_ = fmt.Sprintf("ignored: %q", cmd)
		}
	}
}
