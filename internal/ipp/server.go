package ipp

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"mfc465cn/internal/transport"
)

// IPP Job State enums (RFC 8011 §5.3.7).
const (
	JobStatePending           int32 = 3
	JobStatePendingHeld       int32 = 4
	JobStateProcessing        int32 = 5
	JobStateProcessingStopped int32 = 6
	JobStateCanceled          int32 = 7
	JobStateAborted           int32 = 8
	JobStateCompleted         int32 = 9
)

// IPP Printer State enums (RFC 8011 §5.4.11).
const (
	PrinterStateIdle       int32 = 3
	PrinterStateProcessing int32 = 4
	PrinterStateStopped    int32 = 5
)

// Config configures the local IPP Everywhere server.
type Config struct {
	PrinterName string           // Display / DNS-SD name (default "Brother MFC-465CN")
	Location    string           // Optional printer-location
	UUID        string           // Stable printer UUID (default deterministic urn:uuid:...)
	Sender      transport.Sender // Backend transport (RawTCP :9100 or LPD :515)
	Logger      *log.Logger
}

// JobRecord tracks the lifecycle of one IPP print job.
type JobRecord struct {
	ID            int32
	URI           string
	Name          string
	User          string
	State         int32
	StateReasons  string
	Intent        PrintIntent
	Impressions   int32
	CreatedAt     int32
	ProcessingAt  int32
	CompletedAt   int32
	ErrorMsg      string
	cancel        context.CancelFunc
}

// Server implements an IPP Everywhere 2.0 / AirPrint HTTP handler.
type Server struct {
	cfg       Config
	startTime time.Time

	mu        sync.Mutex
	nextJobID int32
	jobs      map[int32]*JobRecord
	active    int // number of jobs currently processing

	// printMu serializes wire transmission to the single physical printer.
	printMu sync.Mutex
}

// NewServer creates a new IPP Everywhere server.
func NewServer(cfg Config) *Server {
	if cfg.PrinterName == "" {
		cfg.PrinterName = "Brother MFC-465CN"
	}
	if cfg.UUID == "" {
		cfg.UUID = "urn:uuid:465c0000-b707-465c-8000-000000465c01"
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	return &Server{
		cfg:       cfg,
		startTime: time.Now(),
		nextJobID: 1,
		jobs:      make(map[int32]*JobRecord),
	}
}

func (s *Server) upTime() int32 {
	sec := int32(time.Since(s.startTime).Seconds())
	if sec < 1 {
		sec = 1
	}
	return sec
}

// ServeHTTP handles HTTP POST requests carrying application/ipp payloads.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, "%s IPP Everywhere Server\nEndpoint: /ipp/print\n", s.cfg.PrinterName)
		}
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	req, err := ParseRequest(r.Body)
	if err != nil {
		s.cfg.Logger.Printf("ipp: parse error from %s: %v", r.RemoteAddr, err)
		http.Error(w, "Bad IPP Request", http.StatusBadRequest)
		return
	}

	printerURI := s.effectivePrinterURI(r, req)
	resp := s.dispatch(r.Context(), req, r.Body, printerURI)

	raw := resp.Encode()
	w.Header().Set("Content-Type", "application/ipp")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) effectivePrinterURI(r *http.Request, req *Request) string {
	if uri, ok := req.StringAttr(TagOperationAttributes, "printer-uri"); ok && uri != "" {
		return uri
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1:8631"
	}
	return fmt.Sprintf("ipp://%s/ipp/print", host)
}

func (s *Server) baseResponse(req *Request, status uint16, msg string) *Response {
	verMaj, verMin := req.VersionMajor, req.VersionMinor
	if verMaj == 0 {
		verMaj, verMin = 2, 0
	}
	opAttrs := []Attribute{
		StrAttr(TagCharset, "attributes-charset", "utf-8"),
		StrAttr(TagNaturalLanguage, "attributes-natural-language", "en"),
	}
	if msg != "" {
		opAttrs = append(opAttrs, StrAttr(TagTextWithoutLang, "status-message", msg))
	}
	return &Response{
		VersionMajor: verMaj,
		VersionMinor: verMin,
		StatusCode:   status,
		RequestID:    req.RequestID,
		Groups: []Group{
			{Tag: TagOperationAttributes, Attributes: opAttrs},
		},
	}
}

func (s *Server) dispatch(ctx context.Context, req *Request, body io.Reader, printerURI string) *Response {
	switch req.OperationID {
	case OpGetPrinterAttributes:
		return s.handleGetPrinterAttributes(req, printerURI)
	case OpValidateJob:
		return s.handleValidateJob(req)
	case OpPrintJob:
		return s.handlePrintJob(ctx, req, body, printerURI)
	case OpCreateJob:
		return s.handleCreateJob(req, printerURI)
	case OpSendDocument:
		return s.handleSendDocument(ctx, req, body, printerURI)
	case OpGetJobAttributes:
		return s.handleGetJobAttributes(req, printerURI)
	case OpGetJobs:
		return s.handleGetJobs(req, printerURI)
	case OpCancelJob:
		return s.handleCancelJob(req)
	case OpIdentifyPrinter:
		s.cfg.Logger.Printf("ipp: Identify-Printer requested")
		return s.baseResponse(req, StatusOK, "successful-ok")
	default:
		s.cfg.Logger.Printf("ipp: unsupported operation %#04x", req.OperationID)
		return s.baseResponse(req, StatusServerErrorOperationNotSupport, "server-error-operation-not-supported")
	}
}

var supportedDocFormats = []string{
	"image/pwg-raster",
	"image/urf",
	"image/jpeg",
	"image/png",
	"application/octet-stream",
}

func isSupportedFormat(fmtStr string) bool {
	if fmtStr == "" {
		return true
	}
	for _, f := range supportedDocFormats {
		if strings.EqualFold(f, fmtStr) {
			return true
		}
	}
	return false
}

func (s *Server) handleGetPrinterAttributes(req *Request, printerURI string) *Response {
	requested := req.StringsAttr(TagOperationAttributes, "requested-attributes")
	wantAll := len(requested) == 0
	wantSet := make(map[string]bool, len(requested))
	for _, name := range requested {
		if name == "all" || name == "printer-description" || name == "job-template" {
			wantAll = true
		}
		wantSet[name] = true
	}

	allAttrs := s.printerAttributes(printerURI)
	var filtered []Attribute
	if wantAll {
		filtered = allAttrs
	} else {
		for _, a := range allAttrs {
			if wantSet[a.Name] {
				filtered = append(filtered, a)
			}
		}
	}

	resp := s.baseResponse(req, StatusOK, "")
	resp.Groups = append(resp.Groups, Group{
		Tag:        TagPrinterAttributes,
		Attributes: filtered,
	})
	return resp
}

func (s *Server) printerAttributes(printerURI string) []Attribute {
	s.mu.Lock()
	state := PrinterStateIdle
	if s.active > 0 {
		state = PrinterStateProcessing
	}
	queued := int32(0)
	for _, j := range s.jobs {
		if j.State == JobStatePending || j.State == JobStatePendingHeld || j.State == JobStateProcessing {
			queued++
		}
	}
	s.mu.Unlock()

	// Margin values in hundredths of a millimeter matching MFC-465CN 'S' margins @ 600 DPI:
	//   L/R ~ 116 dots = 4.91 mm -> 491
	//   T/B ~ 132 dots = 5.59 mm -> 559
	const (
		marginLR int32 = 491
		marginTB int32 = 559
	)

	makeMediaCol := func(xDim, yDim int32) []Attribute {
		return []Attribute{
			CollectionAttrVal("media-size", []Attribute{
				Int32Attr(TagInteger, "x-dimension", xDim),
				Int32Attr(TagInteger, "y-dimension", yDim),
			}),
			StrAttr(TagKeyword, "media-type", "stationery"),
			Int32Attr(TagInteger, "media-left-margin", marginLR),
			Int32Attr(TagInteger, "media-right-margin", marginLR),
			Int32Attr(TagInteger, "media-top-margin", marginTB),
			Int32Attr(TagInteger, "media-bottom-margin", marginTB),
		}
	}

	letterCol := makeMediaCol(21590, 27940) // 8.5 x 11.0 in
	a4Col := makeMediaCol(21000, 29700)     // 210 x 297 mm

	httpInfoURI := strings.Replace(printerURI, "ipp://", "http://", 1)
	if idx := strings.Index(httpInfoURI, "/ipp/"); idx > 0 {
		httpInfoURI = httpInfoURI[:idx] + "/"
	}

	return []Attribute{
		StrAttr(TagURI, "printer-uri-supported", printerURI),
		StrAttr(TagURI, "printer-more-info", httpInfoURI),
		StrAttr(TagKeyword, "uri-security-supported", "none"),
		StrAttr(TagKeyword, "uri-authentication-supported", "none"),
		StrAttr(TagNameWithoutLang, "printer-name", s.cfg.PrinterName),
		StrAttr(TagTextWithoutLang, "printer-info", s.cfg.PrinterName),
		StrAttr(TagTextWithoutLang, "printer-location", s.cfg.Location),
		StrAttr(TagTextWithoutLang, "printer-make-and-model", "Brother MFC-465CN"),
		StrAttr(TagTextWithoutLang, "printer-device-id", "MFG:Brother;MDL:MFC-465CN;CMD:HBP,BRPJL;CLS:PRINTER;DES:Brother MFC-465CN;"),
		StrAttr(TagNameWithoutLang, "printer-dns-sd-name", s.cfg.PrinterName),
		StrAttr(TagURI, "printer-uuid", s.cfg.UUID),
		Int32Attr(TagEnum, "printer-state", state),
		StrAttr(TagKeyword, "printer-state-reasons", "none"),
		BoolAttrVal("printer-is-accepting-jobs", true),
		Int32Attr(TagInteger, "queued-job-count", queued),
		Int32Attr(TagInteger, "printer-up-time", s.upTime()),
		StrAttr(TagKeyword, "ipp-versions-supported", "1.1", "2.0"),
		Int32Attr(TagEnum, "operations-supported",
			int32(OpPrintJob),
			int32(OpValidateJob),
			int32(OpCreateJob),
			int32(OpSendDocument),
			int32(OpCancelJob),
			int32(OpGetJobAttributes),
			int32(OpGetJobs),
			int32(OpGetPrinterAttributes),
			int32(OpIdentifyPrinter),
		),
		StrAttr(TagCharset, "charset-configured", "utf-8"),
		StrAttr(TagCharset, "charset-supported", "utf-8"),
		StrAttr(TagNaturalLanguage, "natural-language-configured", "en"),
		StrAttr(TagNaturalLanguage, "generated-natural-language-supported", "en"),
		StrAttr(TagMimeMediaType, "document-format-default", "image/pwg-raster"),
		StrAttr(TagMimeMediaType, "document-format-supported", supportedDocFormats...),
		StrAttr(TagKeyword, "compression-supported", "none"),
		StrAttr(TagKeyword, "pdl-override-supported", "attempted"),
		BoolAttrVal("color-supported", true),
		StrAttr(TagKeyword, "print-color-mode-default", "color"),
		StrAttr(TagKeyword, "print-color-mode-supported", "color", "monochrome", "auto"),
		ResolutionAttr("printer-resolution-default", Resolution{CrossFeed: 600, Feed: 600, Units: 3}),
		ResolutionAttr("printer-resolution-supported",
			Resolution{CrossFeed: 600, Feed: 600, Units: 3},
			Resolution{CrossFeed: 300, Feed: 300, Units: 3},
		),
		Int32Attr(TagEnum, "print-quality-default", 4),
		Int32Attr(TagEnum, "print-quality-supported", 4),
		StrAttr(TagKeyword, "sides-default", "one-sided"),
		StrAttr(TagKeyword, "sides-supported", "one-sided"),
		Int32Attr(TagInteger, "copies-default", 1),
		RangeAttr("copies-supported", 1, 99),
		Int32Attr(TagEnum, "orientation-requested-default", 3),
		Int32Attr(TagEnum, "orientation-requested-supported", 3, 4),
		StrAttr(TagKeyword, "media-default", "na_letter_8.5x11in"),
		StrAttr(TagKeyword, "media-supported", "na_letter_8.5x11in", "iso_a4_210x297mm"),
		StrAttr(TagKeyword, "media-ready", "na_letter_8.5x11in", "iso_a4_210x297mm"),
		StrAttr(TagKeyword, "media-type-supported", "stationery"),
		Int32Attr(TagInteger, "media-left-margin-supported", marginLR),
		Int32Attr(TagInteger, "media-right-margin-supported", marginLR),
		Int32Attr(TagInteger, "media-top-margin-supported", marginTB),
		Int32Attr(TagInteger, "media-bottom-margin-supported", marginTB),
		StrAttr(TagKeyword, "media-col-supported",
			"media-size", "media-type",
			"media-left-margin", "media-right-margin",
			"media-top-margin", "media-bottom-margin",
		),
		CollectionAttrVal("media-col-default", letterCol),
		CollectionAttrVal("media-col-ready", letterCol, a4Col),
		CollectionAttrVal("media-col-database", letterCol, a4Col),
		ResolutionAttr("pwg-raster-document-resolution-supported",
			Resolution{CrossFeed: 600, Feed: 600, Units: 3},
			Resolution{CrossFeed: 300, Feed: 300, Units: 3},
		),
		StrAttr(TagKeyword, "pwg-raster-document-sheet-back", "normal"),
		StrAttr(TagKeyword, "pwg-raster-document-type-supported", "srgb_8", "sgray_8", "black_1"),
		StrAttr(TagKeyword, "urf-supported", "V1.4", "CP1", "W8", "SRGB24", "RS300-600", "DM1", "IS1", "MT1"),
		BoolAttrVal("multiple-document-jobs-supported", false),
		StrAttr(TagKeyword, "which-jobs-supported", "completed", "not-completed", "all"),
		StrAttr(TagKeyword, "job-creation-attributes-supported",
			"copies", "media", "media-col", "orientation-requested",
			"print-color-mode", "print-quality", "printer-resolution", "sides",
		),
		StrAttr(TagKeyword, "printer-kind", "document", "photo"),
		Int32Attr(TagInteger, "pages-per-minute", 12),
		Int32Attr(TagInteger, "pages-per-minute-color", 10),
	}
}

func extractIntent(req *Request) PrintIntent {
	intent := PrintIntent{Copies: 1}
	if df, ok := req.StringAttr(TagOperationAttributes, "document-format"); ok {
		intent.DocumentFormat = strings.ToLower(df)
	}
	if cm, ok := req.StringAttr(TagJobAttributes, "print-color-mode"); ok {
		intent.ColorMode = strings.ToLower(cm)
	}
	if m, ok := req.StringAttr(TagJobAttributes, "media"); ok {
		intent.Media = m
	} else if col, ok := req.CollectionAttr(TagJobAttributes, "media-col"); ok {
		intent.Media = mediaFromCollection(col)
	}
	if c, ok := req.IntAttr(TagJobAttributes, "copies"); ok && c >= 1 && c <= 99 {
		intent.Copies = int(c)
	}
	return intent
}

func mediaFromCollection(col []Attribute) string {
	for _, m := range col {
		if m.Name == "media-size" && len(m.Values) > 0 && m.Values[0].Tag == TagBegCollection {
			var xDim, yDim int32
			for _, sm := range m.Values[0].Collection {
				if len(sm.Values) == 0 || len(sm.Values[0].Raw) != 4 {
					continue
				}
				v := int32(binary.BigEndian.Uint32(sm.Values[0].Raw))
				if sm.Name == "x-dimension" {
					xDim = v
				} else if sm.Name == "y-dimension" {
					yDim = v
				}
			}
			// A4 is 21000 x 29700; Letter is 21590 x 27940.
			if yDim > 28800 || (xDim > 0 && xDim <= 21200) {
				return "iso_a4_210x297mm"
			}
			if xDim > 0 || yDim > 0 {
				return "na_letter_8.5x11in"
			}
		}
	}
	return ""
}

func (s *Server) handleValidateJob(req *Request) *Response {
	df, _ := req.StringAttr(TagOperationAttributes, "document-format")
	if !isSupportedFormat(df) {
		return s.baseResponse(req, StatusClientErrorDocumentFormat, fmt.Sprintf("unsupported document-format: %s", df))
	}
	return s.baseResponse(req, StatusOK, "successful-ok")
}

func (s *Server) createJobRecord(req *Request, printerURI string, state int32) *JobRecord {
	jobName, _ := req.StringAttr(TagOperationAttributes, "job-name")
	if jobName == "" {
		jobName = "Untitled"
	}
	user, _ := req.StringAttr(TagOperationAttributes, "requesting-user-name")
	if user == "" {
		user = "anonymous"
	}
	now := s.upTime()

	s.mu.Lock()
	id := s.nextJobID
	s.nextJobID++
	jobURI := fmt.Sprintf("%s/%d", strings.TrimRight(printerURI, "/"), id)
	rec := &JobRecord{
		ID:           id,
		URI:          jobURI,
		Name:         jobName,
		User:         user,
		State:        state,
		StateReasons: "job-incoming",
		Intent:       extractIntent(req),
		CreatedAt:    now,
	}
	s.jobs[id] = rec
	s.mu.Unlock()
	return rec
}

func (s *Server) handleCreateJob(req *Request, printerURI string) *Response {
	rec := s.createJobRecord(req, printerURI, JobStatePendingHeld)
	s.cfg.Logger.Printf("ipp: Create-Job #%d name=%q user=%q media=%q color=%q copies=%d",
		rec.ID, rec.Name, rec.User, rec.Intent.Media, rec.Intent.ColorMode, rec.Intent.Copies)

	resp := s.baseResponse(req, StatusOK, "")
	resp.Groups = append(resp.Groups, Group{
		Tag:        TagJobAttributes,
		Attributes: s.jobAttributes(rec, printerURI),
	})
	return resp
}

func (s *Server) handlePrintJob(ctx context.Context, req *Request, body io.Reader, printerURI string) *Response {
	df, _ := req.StringAttr(TagOperationAttributes, "document-format")
	if !isSupportedFormat(df) {
		return s.baseResponse(req, StatusClientErrorDocumentFormat, fmt.Sprintf("unsupported document-format: %s", df))
	}
	rec := s.createJobRecord(req, printerURI, JobStateProcessing)
	s.cfg.Logger.Printf("ipp: Print-Job #%d name=%q format=%q media=%q color=%q copies=%d",
		rec.ID, rec.Name, rec.Intent.DocumentFormat, rec.Intent.Media, rec.Intent.ColorMode, rec.Intent.Copies)

	if err := s.processAndSend(ctx, rec, body); err != nil {
		s.cfg.Logger.Printf("ipp: Print-Job #%d failed: %v", rec.ID, err)
		resp := s.baseResponse(req, StatusServerErrorInternal, err.Error())
		resp.Groups = append(resp.Groups, Group{
			Tag:        TagJobAttributes,
			Attributes: s.jobAttributes(rec, printerURI),
		})
		return resp
	}

	resp := s.baseResponse(req, StatusOK, "")
	resp.Groups = append(resp.Groups, Group{
		Tag:        TagJobAttributes,
		Attributes: s.jobAttributes(rec, printerURI),
	})
	return resp
}

func (s *Server) handleSendDocument(ctx context.Context, req *Request, body io.Reader, printerURI string) *Response {
	rec, ok := s.lookupJob(req)
	if !ok {
		return s.baseResponse(req, StatusClientErrorNotFound, "job not found")
	}
	df, _ := req.StringAttr(TagOperationAttributes, "document-format")
	if !isSupportedFormat(df) {
		return s.baseResponse(req, StatusClientErrorDocumentFormat, fmt.Sprintf("unsupported document-format: %s", df))
	}
	if df != "" {
		s.mu.Lock()
		rec.Intent.DocumentFormat = strings.ToLower(df)
		s.mu.Unlock()
	}

	s.cfg.Logger.Printf("ipp: Send-Document job #%d format=%q", rec.ID, rec.Intent.DocumentFormat)

	if err := s.processAndSend(ctx, rec, body); err != nil {
		s.cfg.Logger.Printf("ipp: Send-Document job #%d failed: %v", rec.ID, err)
		resp := s.baseResponse(req, StatusServerErrorInternal, err.Error())
		resp.Groups = append(resp.Groups, Group{
			Tag:        TagJobAttributes,
			Attributes: s.jobAttributes(rec, printerURI),
		})
		return resp
	}

	resp := s.baseResponse(req, StatusOK, "")
	resp.Groups = append(resp.Groups, Group{
		Tag:        TagJobAttributes,
		Attributes: s.jobAttributes(rec, printerURI),
	})
	return resp
}

func (s *Server) processAndSend(ctx context.Context, rec *JobRecord, body io.Reader) error {
	jobCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	rec.State = JobStateProcessing
	rec.StateReasons = "job-printing"
	rec.ProcessingAt = s.upTime()
	rec.cancel = cancel
	s.active++
	intent := rec.Intent
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		s.active--
		rec.cancel = nil
		s.mu.Unlock()
	}()

	prnBytes, pages, err := EncodeDocument(body, intent)
	if err != nil {
		s.mu.Lock()
		rec.State = JobStateAborted
		rec.StateReasons = "aborted-by-system"
		rec.ErrorMsg = err.Error()
		rec.CompletedAt = s.upTime()
		s.mu.Unlock()
		return err
	}

	if len(prnBytes) > 0 && s.cfg.Sender != nil {
		s.printMu.Lock()
		copies := intent.Copies
		if copies < 1 {
			copies = 1
		}
		var sendErr error
		for c := 0; c < copies; c++ {
			if _, sendErr = s.cfg.Sender.Send(jobCtx, prnBytes, rec.Name); sendErr != nil {
				break
			}
		}
		s.printMu.Unlock()

		if sendErr != nil {
			s.mu.Lock()
			if jobCtx.Err() != nil {
				rec.State = JobStateCanceled
				rec.StateReasons = "job-canceled-by-user"
			} else {
				rec.State = JobStateAborted
				rec.StateReasons = "aborted-by-system"
			}
			rec.ErrorMsg = sendErr.Error()
			rec.CompletedAt = s.upTime()
			s.mu.Unlock()
			return sendErr
		}
	}

	s.mu.Lock()
	rec.Impressions = int32(pages * max(intent.Copies, 1))
	rec.State = JobStateCompleted
	rec.StateReasons = "job-completed-successfully"
	rec.CompletedAt = s.upTime()
	s.mu.Unlock()

	s.cfg.Logger.Printf("ipp: job #%d completed (%d page(s), %d copies, %d wire bytes)",
		rec.ID, pages, max(intent.Copies, 1), len(prnBytes))
	return nil
}

func (s *Server) lookupJob(req *Request) (*JobRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if id, ok := req.IntAttr(TagOperationAttributes, "job-id"); ok {
		rec, exists := s.jobs[id]
		return rec, exists
	}
	if uri, ok := req.StringAttr(TagOperationAttributes, "job-uri"); ok {
		for _, rec := range s.jobs {
			if rec.URI == uri {
				return rec, true
			}
		}
	}
	return nil, false
}

func (s *Server) handleGetJobAttributes(req *Request, printerURI string) *Response {
	rec, ok := s.lookupJob(req)
	if !ok {
		return s.baseResponse(req, StatusClientErrorNotFound, "job not found")
	}
	resp := s.baseResponse(req, StatusOK, "")
	resp.Groups = append(resp.Groups, Group{
		Tag:        TagJobAttributes,
		Attributes: s.jobAttributes(rec, printerURI),
	})
	return resp
}

func (s *Server) handleGetJobs(req *Request, printerURI string) *Response {
	which, _ := req.StringAttr(TagOperationAttributes, "which-jobs")
	if which == "" {
		which = "not-completed"
	}
	limit, hasLimit := req.IntAttr(TagOperationAttributes, "limit")

	s.mu.Lock()
	var list []*JobRecord
	for _, rec := range s.jobs {
		completed := rec.State >= JobStateCanceled
		switch which {
		case "completed":
			if !completed {
				continue
			}
		case "not-completed":
			if completed {
				continue
			}
		}
		list = append(list, rec)
	}
	s.mu.Unlock()

	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	if hasLimit && limit > 0 && int(limit) < len(list) {
		list = list[:limit]
	}

	resp := s.baseResponse(req, StatusOK, "")
	for _, rec := range list {
		resp.Groups = append(resp.Groups, Group{
			Tag:        TagJobAttributes,
			Attributes: s.jobAttributes(rec, printerURI),
		})
	}
	return resp
}

func (s *Server) handleCancelJob(req *Request) *Response {
	rec, ok := s.lookupJob(req)
	if !ok {
		return s.baseResponse(req, StatusClientErrorNotFound, "job not found")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.State >= JobStateCanceled {
		return s.baseResponse(req, StatusClientErrorNotPossible, "job already completed or canceled")
	}
	if rec.cancel != nil {
		rec.cancel()
	}
	rec.State = JobStateCanceled
	rec.StateReasons = "job-canceled-by-user"
	rec.CompletedAt = s.upTime()
	return s.baseResponse(req, StatusOK, "successful-ok")
}

func (s *Server) jobAttributes(rec *JobRecord, printerURI string) []Attribute {
	s.mu.Lock()
	defer s.mu.Unlock()

	attrs := []Attribute{
		Int32Attr(TagInteger, "job-id", rec.ID),
		StrAttr(TagURI, "job-uri", rec.URI),
		StrAttr(TagURI, "job-printer-uri", printerURI),
		StrAttr(TagNameWithoutLang, "job-name", rec.Name),
		StrAttr(TagNameWithoutLang, "job-originating-user-name", rec.User),
		Int32Attr(TagEnum, "job-state", rec.State),
		StrAttr(TagKeyword, "job-state-reasons", rec.StateReasons),
		Int32Attr(TagInteger, "job-impressions-completed", rec.Impressions),
		Int32Attr(TagInteger, "time-at-creation", rec.CreatedAt),
		Int32Attr(TagInteger, "job-printer-up-time", s.upTime()),
	}
	if rec.ProcessingAt > 0 {
		attrs = append(attrs, Int32Attr(TagInteger, "time-at-processing", rec.ProcessingAt))
	}
	if rec.CompletedAt > 0 {
		attrs = append(attrs, Int32Attr(TagInteger, "time-at-completed", rec.CompletedAt))
	}
	return attrs
}
