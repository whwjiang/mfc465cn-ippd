package escl

import (
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mfc465cn/internal/scan"
)

type mockScanner struct {
	lastReq scan.Request
	pages   []image.Image
}

func (m *mockScanner) Scan(_ context.Context, req scan.Request) ([]image.Image, error) {
	m.lastReq = req
	return m.pages, nil
}

func TestESCLCapabilitiesStatusAndScanJob(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 10, G: 120, B: 220, A: 255})
		}
	}
	mock := &mockScanner{pages: []image.Image{img}}
	srv := NewServer(Config{
		MakeAndModel: "Brother MFC-465CN",
		Scanner:      mock,
		Logger:       log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. GET /eSCL/ScannerCapabilities
	resp, err := http.Get(ts.URL + "/eSCL/ScannerCapabilities")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Brother MFC-465CN") {
		t.Fatalf("capabilities status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. GET /eSCL/ScannerStatus
	resp, err = http.Get(ts.URL + "/eSCL/ScannerStatus")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<pwg:State>Idle</pwg:State>") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
	}

	// 3. POST /eSCL/ScanJobs -> 201 Created + Location
	scanXML := `<?xml version="1.0" encoding="UTF-8"?>
<scan:ScanSettings xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm" xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03">
  <pwg:Version>2.63</pwg:Version>
  <scan:InputSource>Platen</scan:InputSource>
  <scan:ColorMode>RGB24</scan:ColorMode>
  <pwg:DocumentFormat>image/png</pwg:DocumentFormat>
  <scan:XResolution>300</scan:XResolution>
  <scan:YResolution>300</scan:YResolution>
  <scan:ScanRegions>
    <scan:ScanRegion>
      <pwg:Height>3300</pwg:Height>
      <pwg:Width>2550</pwg:Width>
      <pwg:XOffset>0</pwg:XOffset>
      <pwg:YOffset>0</pwg:YOffset>
    </scan:ScanRegion>
  </scan:ScanRegions>
</scan:ScanSettings>`
	resp, err = http.Post(ts.URL+"/eSCL/ScanJobs", "text/xml", strings.NewReader(scanXML))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST ScanJobs status=%d, want 201", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "/eSCL/ScanJobs/") {
		t.Fatalf("missing Location header: %q", loc)
	}

	// 4. GET NextDocument -> valid PNG
	resp, err = http.Get(loc + "/NextDocument")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("NextDocument status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	decoded, err := png.Decode(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if decoded.Bounds().Dx() != 64 || decoded.Bounds().Dy() != 48 {
		t.Fatalf("decoded bounds=%v", decoded.Bounds())
	}
	if mock.lastReq.DPI != 300 || mock.lastReq.Width != 2550 || mock.lastReq.Height != 3300 {
		t.Fatalf("scan req=%+v", mock.lastReq)
	}

	// 5. Second NextDocument -> 404 (no more pages)
	resp, err = http.Get(loc + "/NextDocument")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second NextDocument status=%d, want 404", resp.StatusCode)
	}

	// 6. Test JPEG default format + DELETE
	resp, err = http.Post(ts.URL+"/eSCL/ScanJobs", "text/xml", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc2 := resp.Header.Get("Location")
	resp, err = http.Get(loc2 + "/NextDocument")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("JPEG NextDocument status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if _, err := jpeg.Decode(resp.Body); err != nil {
		resp.Body.Close()
		t.Fatalf("jpeg.Decode: %v", err)
	}
	resp.Body.Close()

	delReq, _ := http.NewRequest(http.MethodDelete, loc2, nil)
	resp, err = http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status=%d, want 200", resp.StatusCode)
	}
}
