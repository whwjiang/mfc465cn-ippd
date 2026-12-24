package ipp

import (
	"bytes"
	"encoding/binary"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"

	"mfc465cn/internal/brother"
	"mfc465cn/internal/transport"
)

func encodeRequest(op uint16, reqID uint32, groups []Group, doc []byte) []byte {
	r := Response{
		VersionMajor: 2,
		VersionMinor: 0,
		StatusCode:   op,
		RequestID:    reqID,
		Groups:       groups,
	}
	b := r.Encode()
	if len(doc) > 0 {
		b = append(b, doc...)
	}
	return b
}

func postIPP(t *testing.T, url string, body []byte) *Request {
	t.Helper()
	resp, err := http.Post(url, "application/ipp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("HTTP POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("HTTP status %d: %s", resp.StatusCode, string(b))
	}
	parsed, err := ParseRequest(resp.Body)
	if err != nil {
		t.Fatalf("ParseRequest on response: %v", err)
	}
	return parsed
}

func TestGetPrinterAttributesAndValidateJob(t *testing.T) {
	srv := NewServer(Config{PrinterName: "Brother MFC-465CN", Logger: log.New(io.Discard, "", 0)})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	uri := "ipp://" + ts.Listener.Addr().String() + "/ipp/print"

	// 1. Get-Printer-Attributes
	reqBody := encodeRequest(OpGetPrinterAttributes, 1, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
		}},
	}, nil)
	res := postIPP(t, ts.URL+"/ipp/print", reqBody)
	if res.OperationID != StatusOK { // StatusCode occupies same offset in Request struct
		t.Fatalf("status=%#04x, want 0", res.OperationID)
	}
	model, ok := res.StringAttr(TagPrinterAttributes, "printer-make-and-model")
	if !ok || model != "Brother MFC-465CN" {
		t.Fatalf("printer-make-and-model=%q ok=%v", model, ok)
	}
	fmts := res.StringsAttr(TagPrinterAttributes, "document-format-supported")
	if len(fmts) < 2 || fmts[0] != "image/pwg-raster" || fmts[1] != "image/urf" {
		t.Fatalf("document-format-supported=%v", fmts)
	}
	urfs := res.StringsAttr(TagPrinterAttributes, "urf-supported")
	if len(urfs) == 0 {
		t.Fatalf("urf-supported missing")
	}

	// 2. Validate-Job with valid image/urf
	valOK := encodeRequest(OpValidateJob, 2, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			StrAttr(TagMimeMediaType, "document-format", "image/urf"),
		}},
	}, nil)
	res = postIPP(t, ts.URL+"/ipp/print", valOK)
	if res.OperationID != StatusOK {
		t.Fatalf("Validate-Job image/urf status=%#04x", res.OperationID)
	}

	// 3. Validate-Job with unsupported application/pdf
	valBad := encodeRequest(OpValidateJob, 3, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			StrAttr(TagMimeMediaType, "document-format", "application/pdf"),
		}},
	}, nil)
	res = postIPP(t, ts.URL+"/ipp/print", valBad)
	if res.OperationID != StatusClientErrorDocumentFormat {
		t.Fatalf("Validate-Job application/pdf status=%#04x, want %#04x", res.OperationID, StatusClientErrorDocumentFormat)
	}
}

func TestEndToEndCreateJobSendDocumentToMock9100(t *testing.T) {
	if _, err := exec.LookPath("gs"); err != nil {
		t.Skip("gs not installed")
	}

	// Start a real TCP mock :9100 printer sink.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	captured := make(chan []byte, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, _ := io.ReadAll(c)
			c.Close()
			captured <- b
		}
	}()

	srv := NewServer(Config{
		PrinterName: "Brother MFC-465CN",
		Sender:      &transport.RawTCP{Address: ln.Addr().String()},
		Logger:      log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	uri := "ipp://" + ts.Listener.Addr().String() + "/ipp/print"

	// Generate a 2-page 300 DPI US Letter Apple URF document via Ghostscript:
	// Page 1: 1"x1" black square at (1", 9" from bottom -> 1" from top)
	// Page 2: 2"x1" pure red rectangle
	ps := `%!PS-Adobe-3.0
<</PageSize [612 792]>> setpagedevice
0 0 0 setrgbcolor
72 648 72 72 rectfill
showpage
<</PageSize [612 792]>> setpagedevice
1 0 0 setrgbcolor
72 576 144 72 rectfill
showpage
`
	gsCmd := exec.Command("gs", "-q", "-dNOPAUSE", "-dBATCH",
		"-sDEVICE=appleraster", "-r300", "-dcupsColorSpace=19", "-dcupsBitsPerColor=8",
		"-sOutputFile=-", "-")
	gsCmd.Stdin = bytes.NewBufferString(ps)
	urfDoc, err := gsCmd.Output()
	if err != nil {
		t.Fatalf("gs appleraster: %v", err)
	}

	// Step 1: Create-Job (the flow macOS CUPS uses)
	createBody := encodeRequest(OpCreateJob, 10, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			StrAttr(TagNameWithoutLang, "requesting-user-name", "tester"),
			StrAttr(TagNameWithoutLang, "job-name", "TwoPageURF"),
		}},
		{Tag: TagJobAttributes, Attributes: []Attribute{
			StrAttr(TagKeyword, "media", "na_letter_8.5x11in"),
			StrAttr(TagKeyword, "print-color-mode", "color"),
		}},
	}, nil)
	createRes := postIPP(t, ts.URL+"/ipp/print", createBody)
	if createRes.OperationID != StatusOK {
		t.Fatalf("Create-Job status=%#04x", createRes.OperationID)
	}
	jobID, ok := createRes.IntAttr(TagJobAttributes, "job-id")
	if !ok || jobID != 1 {
		t.Fatalf("Create-Job job-id=%d ok=%v", jobID, ok)
	}

	// Step 2: Send-Document with the 2-page URF payload
	sendBody := encodeRequest(OpSendDocument, 11, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			Int32Attr(TagInteger, "job-id", jobID),
			StrAttr(TagMimeMediaType, "document-format", "image/urf"),
			BoolAttrVal("last-document", true),
		}},
	}, urfDoc)
	sendRes := postIPP(t, ts.URL+"/ipp/print", sendBody)
	if sendRes.OperationID != StatusOK {
		t.Fatalf("Send-Document status=%#04x", sendRes.OperationID)
	}
	state, _ := sendRes.IntAttr(TagJobAttributes, "job-state")
	if state != JobStateCompleted {
		t.Fatalf("job-state=%d, want %d (completed)", state, JobStateCompleted)
	}

	// Step 3: Verify Get-Job-Attributes and Get-Jobs
	gjaBody := encodeRequest(OpGetJobAttributes, 12, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			Int32Attr(TagInteger, "job-id", jobID),
		}},
	}, nil)
	gjaRes := postIPP(t, ts.URL+"/ipp/print", gjaBody)
	if gjaRes.OperationID != StatusOK {
		t.Fatalf("Get-Job-Attributes status=%#04x", gjaRes.OperationID)
	}
	impr, _ := gjaRes.IntAttr(TagJobAttributes, "job-impressions-completed")
	if impr != 2 {
		t.Fatalf("job-impressions-completed=%d, want 2", impr)
	}

	// Step 4: Decode the raw Brother .prn received by mock TCP :9100 sink using prndump!
	prnBytes := <-captured
	job, err := brother.DecodeBytes(prnBytes)
	if err != nil {
		t.Fatalf("brother.DecodeBytes on mock-9100 output failed: %v", err)
	}
	if len(job.Pages) != 2 {
		t.Fatalf("decoded pages=%d, want 2", len(job.Pages))
	}

	// Page 1: 1"x1" black square at physical (1", 1") -> minus hardware margin (116, 132) -> ~(484, 468)-(1083, 1067).
	p1 := job.Pages[0]
	if p1.PaperCode != brother.PaperLetter.Code || !p1.IsColor() {
		t.Fatalf("p1 paper=%#x color=%v", p1.PaperCode, p1.IsColor())
	}
	if p1.NonZeroPixels(brother.PlaneK) == 0 || p1.NonZeroPixels(brother.PlaneC) != 0 {
		t.Fatalf("p1 black square expected pure K ink, got C=%d M=%d Y=%d K=%d",
			p1.NonZeroPixels(0), p1.NonZeroPixels(1), p1.NonZeroPixels(2), p1.NonZeroPixels(3))
	}
	x0, y0, x1, y1, ok := p1.BoundingBox(brother.PlaneK)
	if !ok || x0 < 470 || x0 > 500 || y0 < 455 || y0 > 485 || (x1-x0) < 590 || (x1-x0) > 610 {
		t.Fatalf("p1 black square bbox=(%d,%d)-(%d,%d) unexpected for 1\"x1\" at (1\",1\")", x0, y0, x1, y1)
	}

	// Page 2: pure red rectangle -> M + Y ink, zero C and zero K!
	p2 := job.Pages[1]
	if p2.NonZeroPixels(brother.PlaneM) == 0 || p2.NonZeroPixels(brother.PlaneY) == 0 ||
		p2.NonZeroPixels(brother.PlaneC) != 0 || p2.NonZeroPixels(brother.PlaneK) != 0 {
		t.Fatalf("p2 red rect expected M+Y only, got C=%d M=%d Y=%d K=%d",
			p2.NonZeroPixels(0), p2.NonZeroPixels(1), p2.NonZeroPixels(2), p2.NonZeroPixels(3))
	}

	// Also verify Cancel-Job on an open Create-Job.
	create2 := encodeRequest(OpCreateJob, 13, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
		}},
	}, nil)
	c2Res := postIPP(t, ts.URL+"/ipp/print", create2)
	id2, _ := c2Res.IntAttr(TagJobAttributes, "job-id")

	cancelBody := encodeRequest(OpCancelJob, 14, []Group{
		{Tag: TagOperationAttributes, Attributes: []Attribute{
			StrAttr(TagCharset, "attributes-charset", "utf-8"),
			StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
			StrAttr(TagURI, "printer-uri", uri),
			Int32Attr(TagInteger, "job-id", id2),
		}},
	}, nil)
	cancelRes := postIPP(t, ts.URL+"/ipp/print", cancelBody)
	if cancelRes.OperationID != StatusOK {
		t.Fatalf("Cancel-Job status=%#04x", cancelRes.OperationID)
	}
	_ = binary.BigEndian
}
