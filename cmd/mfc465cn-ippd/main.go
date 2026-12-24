package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"mfc465cn/internal/bonjour"
	"mfc465cn/internal/brother"
	"mfc465cn/internal/escl"
	"mfc465cn/internal/ipp"
	"mfc465cn/internal/scan"
	"mfc465cn/internal/transport"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "print-raw":
		if err := runPrintRaw(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `mfc465cn-ippd — Brother MFC-465CN native driver & local IPP/eSCL server

Usage:
  mfc465cn-ippd serve [flags]
  mfc465cn-ippd print-raw [flags] [image1.png|jpg|ppm ...]

Subcommands:
  serve        Run the local IPP Everywhere (AirPrint) print server.
  print-raw    Encode PNG/JPEG/PPM image(s) (or a built-in --self-test page) to
               MFC-465CN .prn format and save to disk or send directly via TCP :9100 / LPD :515.
`)
}

type dumpSender struct {
	dir string
	seq atomic.Uint32
}

func (d *dumpSender) Send(_ context.Context, data []byte, jobName string) (int64, error) {
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		return 0, err
	}
	n := d.seq.Add(1)
	path := filepath.Join(d.dir, fmt.Sprintf("job_%03d.prn", n))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return 0, err
	}
	log.Printf("dump-sink: wrote %d bytes (%s) -> %s", len(data), jobName, path)
	return int64(len(data)), nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listenAddr := fs.String("listen", "127.0.0.1:8631", "HTTP/IPP/eSCL listen address")
	printerAddr := fs.String("printer", "", "MFC-465CN IP or host:port (default port 9100 raw / 515 lpd)")
	scanAddr := fs.String("scan-addr", "", "MFC-465CN scanner address (default <printer-host>:54921)")
	proto := fs.String("protocol", "raw", "printer transport: raw (TCP :9100) or lpd (TCP :515)")
	lpdQueue := fs.String("queue", transport.DefaultLPDQueue, "LPD queue name (when --protocol=lpd)")
	name := fs.String("name", "Brother MFC-465CN", "advertised IPP/eSCL device name")
	location := fs.String("location", "", "advertised printer-location")
	enableBonjour := fs.Bool("bonjour", true, "advertise _ipp._tcp and _uscan._tcp via Bonjour/mDNS when available")
	dumpDir := fs.String("dump-dir", "", "optional directory to save .prn files instead of sending over network")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: mfc465cn-ippd serve [flags]\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	var sender transport.Sender
	switch {
	case *dumpDir != "":
		sender = &dumpSender{dir: *dumpDir}
	case *printerAddr != "":
		switch strings.ToLower(*proto) {
		case "raw", "tcp", "9100":
			sender = &transport.RawTCP{Address: *printerAddr}
		case "lpd", "515":
			sender = &transport.LPD{Address: *printerAddr, Queue: *lpdQueue}
		default:
			return fmt.Errorf("invalid --protocol %q (expected raw or lpd)", *proto)
		}
	default:
		return fmt.Errorf("specify --printer <ip> (or --dump-dir <dir> for dry-run capture)")
	}

	const deviceUUID = "465c0000-b707-465c-8000-000000465c01"
	logger := log.New(os.Stderr, "", log.LstdFlags)
	ippSrv := ipp.NewServer(ipp.Config{
		PrinterName: *name,
		Location:    *location,
		UUID:        "urn:uuid:" + deviceUUID,
		Sender:      sender,
		Logger:      logger,
	})

	// Configure brscan2 TCP 54921 scanner backend if --scan-addr or --printer is provided.
	effectiveScanAddr := strings.TrimSpace(*scanAddr)
	if effectiveScanAddr == "" && *printerAddr != "" {
		host := *printerAddr
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		effectiveScanAddr = net.JoinHostPort(host, scan.DefaultScanPort)
	}
	var scannerBackend scan.Scanner
	if effectiveScanAddr != "" {
		scannerBackend = scan.NewBrscan2Client(effectiveScanAddr)
	}
	esclSrv := escl.NewServer(escl.Config{
		MakeAndModel: *name,
		UUID:         deviceUUID,
		Scanner:      scannerBackend,
		Logger:       logger,
	})

	mux := http.NewServeMux()
	mux.Handle("/ipp/print", ippSrv)
	mux.Handle("/ipp/print/", ippSrv)
	mux.Handle("/eSCL/", esclSrv)
	mux.Handle("/escl/", esclSrv)
	mux.Handle("/", ippSrv)

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", *listenAddr, err)
	}

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var adv *bonjour.Advertiser
	if *enableBonjour {
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
			svcs := bonjour.DefaultServices(*name, tcpAddr.Port, deviceUUID, scannerBackend != nil)
			adv = bonjour.Start(ctx, svcs, logger)
		}
	}

	go func() {
		<-ctx.Done()
		logger.Printf("shutting down IPP/eSCL server...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	targetDesc := *printerAddr
	if *dumpDir != "" {
		targetDesc = "dump-dir:" + *dumpDir
	}
	logger.Printf("mfc465cn-ippd listening on http://%s (IPP: /ipp/print -> %s [%s], eSCL: /eSCL -> %s)",
		ln.Addr().String(), targetDesc, *proto, effectiveScanAddr)
	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	if adv != nil {
		adv.Wait()
	}
	return nil
}

func runPrintRaw(args []string) error {
	fs := flag.NewFlagSet("print-raw", flag.ExitOnError)
	printerAddr := fs.String("printer", "", "printer IP or host:port (default port 9100 raw / 515 lpd)")
	proto := fs.String("protocol", "raw", "transport protocol: raw (TCP :9100) or lpd (TCP :515)")
	lpdQueue := fs.String("queue", transport.DefaultLPDQueue, "LPD queue name (when --protocol=lpd)")
	mode := fs.String("mode", "mono", "print mode: mono or color")
	paperName := fs.String("paper", "Letter", "paper size: Letter or A4")
	bidir := fs.Bool("bidir", true, "enable bi-directional printing")
	fit := fs.Bool("fit", false, "scale input image(s) proportionally to fit printable page")
	selfTest := fs.Bool("self-test", false, "generate a built-in 600 DPI diagnostic test page")
	outPath := fs.String("o", "", "write encoded .prn stream to file")
	timeout := fs.Duration("timeout", 2*time.Minute, "network send timeout")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: mfc465cn-ippd print-raw [flags] [image1 ...]\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *printerAddr == "" && *outPath == "" {
		return fmt.Errorf("specify at least one of --printer <ip> or -o <file.prn>")
	}
	if !*selfTest && fs.NArg() == 0 {
		return fmt.Errorf("provide one or more input images (PNG/JPEG/PPM) or pass --self-test")
	}

	opts := brother.DefaultJobOptions()
	opts.BiDir = *bidir
	switch strings.ToLower(*mode) {
	case "mono", "gray", "grayscale":
		opts.Color = false
	case "color":
		opts.Color = true
	default:
		return fmt.Errorf("invalid --mode %q (expected mono or color)", *mode)
	}
	switch strings.ToLower(*paperName) {
	case "letter", "na-letter", "us-letter":
		opts.Paper = brother.PaperLetter
	case "a4", "iso-a4":
		opts.Paper = brother.PaperA4
	default:
		return fmt.Errorf("invalid --paper %q (expected Letter or A4)", *paperName)
	}

	var buf bytes.Buffer
	enc := brother.NewJobEncoder(&buf)

	if *selfTest {
		img := buildSelfTestPage(opts.Paper, opts.Color)
		if err := enc.EncodeImage(opts, img); err != nil {
			return fmt.Errorf("encode self-test page: %w", err)
		}
	} else {
		for _, path := range fs.Args() {
			img, err := loadImage(path)
			if err != nil {
				return fmt.Errorf("load %s: %w", path, err)
			}
			if *fit {
				img = fitToPage(img, opts.Paper.Width, opts.Paper.Height)
			}
			if err := enc.EncodeImage(opts, img); err != nil {
				return fmt.Errorf("encode %s: %w", path, err)
			}
		}
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("finalize job: %w", err)
	}

	prn := buf.Bytes()
	fmt.Fprintf(os.Stderr, "Encoded %s %s job: %d bytes\n", opts.Paper.Name, *mode, len(prn))

	if *outPath != "" {
		if err := os.WriteFile(*outPath, prn, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", *outPath, err)
		}
		fmt.Fprintf(os.Stderr, "Wrote %s\n", *outPath)
	}

	if *printerAddr != "" {
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()

		var sender transport.Sender
		switch strings.ToLower(*proto) {
		case "raw", "tcp", "9100":
			sender = &transport.RawTCP{Address: *printerAddr}
		case "lpd", "515":
			sender = &transport.LPD{Address: *printerAddr, Queue: *lpdQueue}
		default:
			return fmt.Errorf("invalid --protocol %q (expected raw or lpd)", *proto)
		}
		n, err := sender.Send(ctx, prn, "mfc465cn-print-raw")
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Sent %d bytes to %s (%s)\n", n, *printerAddr, *proto)
	}
	return nil
}

// loadImage loads PNG, JPEG, or raw binary P6 PPM / P5 PGM files.
func loadImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := bufio.NewReader(f)
	magic, err := br.Peek(2)
	if err == nil && (string(magic) == "P6" || string(magic) == "P5") {
		return decodePNM(br)
	}
	img, _, err := image.Decode(br)
	return img, err
}

func decodePNM(br *bufio.Reader) (image.Image, error) {
	readToken := func() (string, error) {
		for {
			b, err := br.ReadByte()
			if err != nil {
				return "", err
			}
			if b == '#' {
				if _, err := br.ReadBytes('\n'); err != nil {
					return "", err
				}
				continue
			}
			if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				var tok []byte
				tok = append(tok, b)
				for {
					nb, err := br.ReadByte()
					if err != nil {
						return string(tok), nil
					}
					if nb == ' ' || nb == '\t' || nb == '\r' || nb == '\n' {
						return string(tok), nil
					}
					tok = append(tok, nb)
				}
			}
		}
	}

	magic, err := readToken()
	if err != nil {
		return nil, err
	}
	wStr, err := readToken()
	if err != nil {
		return nil, err
	}
	hStr, err := readToken()
	if err != nil {
		return nil, err
	}
	maxStr, err := readToken()
	if err != nil {
		return nil, err
	}
	w, err := strconv.Atoi(wStr)
	if err != nil {
		return nil, err
	}
	h, err := strconv.Atoi(hStr)
	if err != nil {
		return nil, err
	}
	maxVal, err := strconv.Atoi(maxStr)
	if err != nil || maxVal != 255 {
		return nil, fmt.Errorf("unsupported PNM maxval %q (only 255 supported)", maxStr)
	}

	switch magic {
	case "P5":
		img := image.NewGray(image.Rect(0, 0, w, h))
		if _, err := io.ReadFull(br, img.Pix); err != nil {
			return nil, err
		}
		return img, nil
	case "P6":
		raw := make([]byte, w*h*3)
		if _, err := io.ReadFull(br, raw); err != nil {
			return nil, err
		}
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for i := 0; i < w*h; i++ {
			img.Pix[i*4+0] = raw[i*3+0]
			img.Pix[i*4+1] = raw[i*3+1]
			img.Pix[i*4+2] = raw[i*3+2]
			img.Pix[i*4+3] = 255
		}
		return img, nil
	default:
		return nil, fmt.Errorf("unsupported PNM format %q", magic)
	}
}

// fitToPage scales src with bilinear interpolation to fit centered inside dstW x dstH on white paper.
func fitToPage(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == 0 || sh == 0 {
		return image.NewRGBA(image.Rect(0, 0, dstW, dstH))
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

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for i := range dst.Pix {
		dst.Pix[i] = 255
	}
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

// buildSelfTestPage generates a crisp 600-DPI geometric calibration & color/grayscale test sheet:
//   - Outer border frame (verifies exact margins and alignment)
//   - 1-inch (600 px) ruler tick marks along top and left edges
//   - Solid & stepped grayscale ramp (0%..100% K)
//   - CMYRGBK color bars (when color=true)
//   - Fine 1px/2px/4px line resolution target and checkerboard
func buildSelfTestPage(paper brother.PaperSpec, isColor bool) *image.RGBA {
	w, h := paper.Width, paper.Height
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 255
	}

	fillRect := func(x0, y0, x1, y1 int, c color.RGBA) {
		if x0 < 0 {
			x0 = 0
		}
		if y0 < 0 {
			y0 = 0
		}
		if x1 > w {
			x1 = w
		}
		if y1 > h {
			y1 = h
		}
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				o := img.PixOffset(x, y)
				img.Pix[o+0] = c.R
				img.Pix[o+1] = c.G
				img.Pix[o+2] = c.B
				img.Pix[o+3] = 255
			}
		}
	}

	black := color.RGBA{0, 0, 0, 255}
	// Outer 8px border inset by 120px (0.2 in) to verify framing & alignment.
	m := 120
	fillRect(m, m, w-m, m+8, black)
	fillRect(m, h-m-8, w-m, h-m, black)
	fillRect(m, m, m+8, h-m, black)
	fillRect(w-m-8, m, w-m, h-m, black)

	// 1-inch (600 px) ruler ticks along top and left border.
	for x := m; x <= w-m; x += 600 {
		fillRect(x, m, x+4, m+80, black)
	}
	for y := m; y <= h-m; y += 600 {
		fillRect(m, y, m+80, y+4, black)
	}

	// 11-step grayscale ramp (0%..100% black).
	rampY := 400
	rampW := (w - 2*300) / 11
	for i := 0; i < 11; i++ {
		v := uint8(255 - (i*255)/10)
		x0 := 300 + i*rampW
		fillRect(x0, rampY, x0+rampW-10, rampY+300, color.RGBA{v, v, v, 255})
	}

	// Smooth horizontal grayscale gradient.
	gradY := 800
	gradX0, gradX1 := 300, w-300
	for x := gradX0; x < gradX1; x++ {
		v := uint8(255 - ((x-gradX0)*255)/(gradX1-gradX0))
		for y := gradY; y < gradY+250; y++ {
			o := img.PixOffset(x, y)
			img.Pix[o+0] = v
			img.Pix[o+1] = v
			img.Pix[o+2] = v
			img.Pix[o+3] = 255
		}
	}

	// Color bars (Cyan, Magenta, Yellow, Red, Green, Blue, Black).
	if isColor {
		palette := []color.RGBA{
			{0, 255, 255, 255},
			{255, 0, 255, 255},
			{255, 255, 0, 255},
			{255, 0, 0, 255},
			{0, 255, 0, 255},
			{0, 0, 255, 255},
			{0, 0, 0, 255},
		}
		barY := 1200
		for _, c := range palette {
			fillRect(300, barY, w-300, barY+220, c)
			barY += 280
		}
	}

	// Fine resolution stripes (1px, 2px, 4px horizontal and vertical) at y=3400.
	baseY := 3400
	for idx, pitch := range []int{2, 4, 8} {
		x0 := 300 + idx*900
		for y := baseY; y < baseY+400; y += pitch {
			fillRect(x0, y, x0+380, y+pitch/2, black)
		}
		for x := x0 + 420; x < x0+800; x += pitch {
			fillRect(x, baseY, x+pitch/2, baseY+400, black)
		}
	}

	// High-contrast 4px checkerboard at y=4000.
	for y := 4000; y < 4600; y += 4 {
		for x := 300; x < 1500; x += 4 {
			if ((x/4)+(y/4))%2 == 0 {
				fillRect(x, y, x+4, y+4, black)
			}
		}
	}

	return img
}
