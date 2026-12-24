package main

import (
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mfc465cn/internal/brother"
)

func main() {
	verbose := flag.Bool("v", false, "print every wire command (including all F feeds)")
	outPrefix := flag.String("o", "", "render decoded pages to PNG (path or prefix)")
	dumpPlanes := flag.Bool("planes", false, "also write separate C/M/Y/K plane PNGs when -o is set")
	cropSpec := flag.String("crop", "", "optional crop rectangle x,y,w,h for PNG output")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] <file.prn>\n\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}

	var cropRect image.Rectangle
	hasCrop := false
	if *cropSpec != "" {
		r, err := parseCrop(*cropSpec)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: invalid -crop: %v\n", err)
			os.Exit(2)
		}
		cropRect = r
		hasCrop = true
	}

	inPath := flag.Arg(0)
	f, err := os.Open(inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()

	job, err := brother.Decode(f)
	if err != nil {
		fmt.Fprintf(os.Stderr, "decode error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("File: %s\n", inPath)
	fmt.Printf("Preamble: %d null bytes | Total commands: %d | Pages: %d\n",
		job.LeadingZeros, len(job.Commands), len(job.Pages))

	if *verbose {
		fmt.Println("\n--- Wire Commands ---")
		for _, c := range job.Commands {
			fmt.Printf("  @%07d  %-10s  %s\n", c.Offset, c.Name, c.Detail)
		}
	}

	for _, pg := range job.Pages {
		paperName := fmt.Sprintf("code=%#02x", pg.PaperCode)
		if spec, ok := brother.PaperByCode(pg.PaperCode); ok {
			paperName = spec.Name
		}
		modeStr := "Mono"
		if pg.IsColor() {
			modeStr = "Color"
		}
		fmt.Printf("\nPage %d: %s %s %dbpp (%dx%d px, line=%d B, comp=M%02x, bidir=%v, nozzles=%d)\n",
			pg.Index, paperName, modeStr, pg.BitsPerPixel(),
			pg.Width, pg.Height, pg.WidthBytes, pg.Compression, pg.BiDir, pg.NozzleCount)
		fmt.Printf("  Header: R=(%#02x,%#02x) N04=%#02x N05=%#02x T=%#02x S=(L=%d R=%d T=%d B=%d)\n",
			pg.ResX, pg.ResY, pg.Thickness, pg.Media, pg.Tray,
			pg.MarginLeft, pg.MarginRight, pg.MarginTop, pg.MarginBottom)
		fmt.Printf("  Raster: feeds=%d (%.1f lines @600dpi), bands=%d, non_empty_lines=%d\n",
			pg.FeedCount, float64(pg.TotalFeed24k)/brother.FeedUnitsPerDot600,
			pg.BandCount, pg.NonEmptyLines)

		for pl := 0; pl < 4; pl++ {
			cnt := pg.NonZeroPixels(pl)
			if cnt == 0 {
				continue
			}
			minX, minY, maxX, maxY, _ := pg.BoundingBox(pl)
			fmt.Printf("  Plane %s: %d ink pixels, bbox=(%d,%d)-(%d,%d)\n",
				brother.PlaneName(pl), cnt, minX, minY, maxX, maxY)
		}

		if *outPrefix != "" {
			if err := writePagePNGs(pg, len(job.Pages), *outPrefix, *dumpPlanes, hasCrop, cropRect); err != nil {
				fmt.Fprintf(os.Stderr, "write PNG error: %v\n", err)
				os.Exit(1)
			}
		}
	}
}

func writePagePNGs(pg *brother.Page, totalPages int, outPrefix string, dumpPlanes bool, hasCrop bool, cropRect image.Rectangle) error {
	base := outPrefix
	if strings.HasSuffix(strings.ToLower(base), ".png") {
		base = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if dir := filepath.Dir(base); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	var mainPath string
	if totalPages == 1 && strings.HasSuffix(strings.ToLower(outPrefix), ".png") {
		mainPath = outPrefix
	} else {
		mainPath = fmt.Sprintf("%s_p%d.png", base, pg.Index)
	}

	rgba := pg.RenderRGBA()
	var imgToSave image.Image = rgba
	if hasCrop {
		imgToSave = rgba.SubImage(cropRect.Intersect(rgba.Bounds()))
	}
	if err := savePNG(mainPath, imgToSave); err != nil {
		return err
	}
	fmt.Printf("  Wrote %s\n", mainPath)

	if dumpPlanes {
		for pl := 0; pl < 4; pl++ {
			if pg.Planes[pl] == nil {
				continue
			}
			pImg := pg.RenderPlane(pl)
			var sub image.Image = pImg
			if hasCrop {
				sub = pImg.SubImage(cropRect.Intersect(pImg.Bounds()))
			}
			pPath := fmt.Sprintf("%s_p%d_%s.png", base, pg.Index, strings.ToLower(brother.PlaneName(pl)))
			if err := savePNG(pPath, sub); err != nil {
				return err
			}
			fmt.Printf("  Wrote %s\n", pPath)
		}
	}
	return nil
}

func savePNG(path string, img image.Image) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

func parseCrop(s string) (image.Rectangle, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return image.Rectangle{}, fmt.Errorf("expected x,y,w,h")
	}
	vals := make([]int, 4)
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return image.Rectangle{}, err
		}
		vals[i] = v
	}
	if vals[2] <= 0 || vals[3] <= 0 {
		return image.Rectangle{}, fmt.Errorf("width and height must be positive")
	}
	return image.Rect(vals[0], vals[1], vals[0]+vals[2], vals[1]+vals[3]), nil
}
