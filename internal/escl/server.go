package escl

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"mfc465cn/internal/scan"
)

// Config configures the eSCL (AirScan) HTTP server.
type Config struct {
	MakeAndModel string
	SerialNumber string
	UUID         string
	Scanner      scan.Scanner
	Logger       *log.Logger
}

type scanJob struct {
	id         string
	req        scan.Request
	format     string // "image/jpeg" or "image/png"
	mu         sync.Mutex
	started    bool
	pages      []image.Image
	nextPage   int
	completed  bool
	canceled   bool
}

// Server implements the Mopria eSCL / Apple AirScan 2.63 HTTP endpoints.
type Server struct {
	cfg     Config
	nextID  atomic.Uint64
	mu      sync.Mutex
	jobs    map[string]*scanJob
	active  int
}

// NewServer creates a new eSCL HTTP server backed by cfg.Scanner.
func NewServer(cfg Config) *Server {
	if cfg.MakeAndModel == "" {
		cfg.MakeAndModel = "Brother MFC-465CN"
	}
	if cfg.SerialNumber == "" {
		cfg.SerialNumber = "MFC465CN-ESCL"
	}
	if cfg.UUID == "" {
		cfg.UUID = "465c0000-b707-465c-8000-000000465c01"
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	return &Server{
		cfg:  cfg,
		jobs: make(map[string]*scanJob),
	}
}

// ServeHTTP dispatches /eSCL/* endpoints.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/eSCL")
	path = strings.TrimPrefix(path, "/escl")

	switch {
	case path == "/ScannerCapabilities" && r.Method == http.MethodGet:
		s.handleCapabilities(w)
	case path == "/ScannerStatus" && r.Method == http.MethodGet:
		s.handleStatus(w)
	case path == "/ScanJobs" && r.Method == http.MethodPost:
		s.handleCreateJob(w, r)
	case strings.HasPrefix(path, "/ScanJobs/"):
		s.handleJobSubpath(w, r, strings.TrimPrefix(path, "/ScanJobs/"))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleCapabilities(w http.ResponseWriter) {
	// eSCL coordinate system is in 1/300 inch (ThreeHundredthsOfInches).
	// Letter/A4 flatbed: 8.5" x 11.69" -> 2550 x 3508.
	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScannerCapabilities xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm" xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03">
  <pwg:Version>2.63</pwg:Version>
  <pwg:MakeAndModel>%s</pwg:MakeAndModel>
  <pwg:SerialNumber>%s</pwg:SerialNumber>
  <scan:UUID>%s</scan:UUID>
  <scan:AdminURI>http://127.0.0.1:8631/</scan:AdminURI>
  <scan:Platen>
    <scan:PlatenInputCaps>
      <scan:MinWidth>16</scan:MinWidth>
      <scan:MaxWidth>2550</scan:MaxWidth>
      <scan:MinHeight>16</scan:MinHeight>
      <scan:MaxHeight>3508</scan:MaxHeight>
      <scan:MaxScanRegions>1</scan:MaxScanRegions>
      <scan:SettingProfiles>
        <scan:SettingProfile>
          <scan:ColorModes>
            <scan:ColorMode>RGB24</scan:ColorMode>
            <scan:ColorMode>Grayscale8</scan:ColorMode>
            <scan:ColorMode>BlackAndWhite1</scan:ColorMode>
          </scan:ColorModes>
          <scan:DocumentFormats>
            <pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat>
            <pwg:DocumentFormat>image/png</pwg:DocumentFormat>
            <scan:DocumentFormatExt>image/jpeg</scan:DocumentFormatExt>
            <scan:DocumentFormatExt>image/png</scan:DocumentFormatExt>
          </scan:DocumentFormats>
          <scan:SupportedResolutions>
            <scan:DiscreteResolutions>
              <scan:DiscreteResolution><scan:XResolution>100</scan:XResolution><scan:YResolution>100</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>150</scan:XResolution><scan:YResolution>150</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>200</scan:XResolution><scan:YResolution>200</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>300</scan:XResolution><scan:YResolution>300</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>600</scan:XResolution><scan:YResolution>600</scan:YResolution></scan:DiscreteResolution>
            </scan:DiscreteResolutions>
          </scan:SupportedResolutions>
          <scan:ColorSpaces>
            <scan:ColorSpace>sRGB</scan:ColorSpace>
          </scan:ColorSpaces>
        </scan:SettingProfile>
      </scan:SettingProfiles>
      <scan:SupportedIntents>
        <scan:Intent>Document</scan:Intent>
        <scan:Intent>TextAndGraphic</scan:Intent>
        <scan:Intent>Photo</scan:Intent>
        <scan:Intent>Preview</scan:Intent>
      </scan:SupportedIntents>
      <scan:MaxOpticalXResolution>600</scan:MaxOpticalXResolution>
      <scan:MaxOpticalYResolution>600</scan:MaxOpticalYResolution>
    </scan:PlatenInputCaps>
  </scan:Platen>
  <scan:Adf>
    <scan:AdfSimplexInputCaps>
      <scan:MinWidth>16</scan:MinWidth>
      <scan:MaxWidth>2550</scan:MaxWidth>
      <scan:MinHeight>16</scan:MinHeight>
      <scan:MaxHeight>4200</scan:MaxHeight>
      <scan:MaxScanRegions>1</scan:MaxScanRegions>
      <scan:SettingProfiles>
        <scan:SettingProfile>
          <scan:ColorModes>
            <scan:ColorMode>RGB24</scan:ColorMode>
            <scan:ColorMode>Grayscale8</scan:ColorMode>
            <scan:ColorMode>BlackAndWhite1</scan:ColorMode>
          </scan:ColorModes>
          <scan:DocumentFormats>
            <pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat>
            <pwg:DocumentFormat>image/png</pwg:DocumentFormat>
          </scan:DocumentFormats>
          <scan:SupportedResolutions>
            <scan:DiscreteResolutions>
              <scan:DiscreteResolution><scan:XResolution>100</scan:XResolution><scan:YResolution>100</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>150</scan:XResolution><scan:YResolution>150</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>200</scan:XResolution><scan:YResolution>200</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>300</scan:XResolution><scan:YResolution>300</scan:YResolution></scan:DiscreteResolution>
            </scan:DiscreteResolutions>
          </scan:SupportedResolutions>
        </scan:SettingProfile>
      </scan:SettingProfiles>
      <scan:SupportedIntents>
        <scan:Intent>Document</scan:Intent>
        <scan:Intent>TextAndGraphic</scan:Intent>
      </scan:SupportedIntents>
    </scan:AdfSimplexInputCaps>
  </scan:Adf>
</scan:ScannerCapabilities>
`, xmlEscape(s.cfg.MakeAndModel), xmlEscape(s.cfg.SerialNumber), xmlEscape(s.cfg.UUID))

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, xmlBody)
}

func (s *Server) handleStatus(w http.ResponseWriter) {
	s.mu.Lock()
	state := "Idle"
	if s.active > 0 {
		state = "Processing"
	}
	var jobXML strings.Builder
	for _, j := range s.jobs {
		jState := "Pending"
		if j.canceled {
			jState = "Canceled"
		} else if j.completed {
			jState = "Completed"
		} else if j.started {
			jState = "Processing"
		}
		fmt.Fprintf(&jobXML, "    <scan:JobInfo><pwg:JobUri>/eSCL/ScanJobs/%s</pwg:JobUri><pwg:JobUuid>%s</pwg:JobUuid><pwg:JobState>%s</pwg:JobState></scan:JobInfo>\n",
			j.id, j.id, jState)
	}
	s.mu.Unlock()

	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScannerStatus xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm" xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03">
  <pwg:Version>2.63</pwg:Version>
  <pwg:State>%s</pwg:State>
  <scan:AdfState>ScannerAdfLoaded</scan:AdfState>
  <scan:Jobs>
%s  </scan:Jobs>
</scan:ScannerStatus>
`, state, jobXML.String())

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, xmlBody)
}

type xmlScanSettings struct {
	InputSource    string `xml:"InputSource"`
	ColorMode      string `xml:"ColorMode"`
	DocumentFormat string `xml:"DocumentFormat"`
	XResolution    int    `xml:"XResolution"`
	YResolution    int    `xml:"YResolution"`
	Brightness     int    `xml:"Brightness"`
	Contrast       int    `xml:"Contrast"`
	ScanRegions    struct {
		Regions []struct {
			Width   int `xml:"Width"`
			Height  int `xml:"Height"`
			XOffset int `xml:"XOffset"`
			YOffset int `xml:"YOffset"`
		} `xml:"ScanRegion"`
	} `xml:"ScanRegions"`
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var settings xmlScanSettings
	if len(bytes.TrimSpace(body)) > 0 {
		if err := xml.Unmarshal(body, &settings); err != nil {
			s.cfg.Logger.Printf("escl: parse ScanSettings warning: %v", err)
		}
	}

	dpi := settings.XResolution
	if dpi <= 0 {
		dpi = 200
	}
	mode := scan.ModeColor
	switch strings.ToLower(settings.ColorMode) {
	case "grayscale8":
		mode = scan.ModeGray
	case "blackandwhite1":
		mode = scan.ModeText
	}
	docFmt := "image/jpeg"
	if strings.EqualFold(settings.DocumentFormat, "image/png") {
		docFmt = "image/png"
	}

	req := scan.Request{
		DPI:        dpi,
		Mode:       mode,
		Brightness: 50,
		Contrast:   50,
		ADF:        strings.EqualFold(settings.InputSource, "Feeder"),
	}
	if len(settings.ScanRegions.Regions) > 0 {
		reg := settings.ScanRegions.Regions[0]
		// Convert eSCL 1/300" units to pixels at target DPI.
		req.X = (reg.XOffset * dpi) / 300
		req.Y = (reg.YOffset * dpi) / 300
		req.Width = (reg.Width * dpi) / 300
		req.Height = (reg.Height * dpi) / 300
	}

	id := fmt.Sprintf("job-%d", s.nextID.Add(1))
	job := &scanJob{
		id:     id,
		req:    req,
		format: docFmt,
	}

	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()

	s.cfg.Logger.Printf("escl: CreateScanJob %s dpi=%d mode=%s format=%s adf=%v region=(%d,%d,%dx%d)",
		id, req.DPI, req.Mode, docFmt, req.ADF, req.X, req.Y, req.Width, req.Height)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	loc := fmt.Sprintf("%s://%s/eSCL/ScanJobs/%s", scheme, r.Host, id)
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleJobSubpath(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]

	s.mu.Lock()
	job, ok := s.jobs[id]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 1 && r.Method == http.MethodDelete {
		job.mu.Lock()
		job.canceled = true
		job.completed = true
		job.mu.Unlock()
		s.cfg.Logger.Printf("escl: deleted job %s", id)
		w.WriteHeader(http.StatusOK)
		return
	}

	if len(parts) == 2 && parts[1] == "NextDocument" && r.Method == http.MethodGet {
		s.handleNextDocument(w, r, job)
		return
	}

	http.NotFound(w, r)
}

func (s *Server) handleNextDocument(w http.ResponseWriter, r *http.Request, job *scanJob) {
	job.mu.Lock()
	defer job.mu.Unlock()

	if job.canceled || job.completed {
		http.NotFound(w, r)
		return
	}

	if !job.started {
		job.started = true
		if s.cfg.Scanner == nil {
			http.Error(w, "scanner backend not configured", http.StatusServiceUnavailable)
			return
		}
		s.mu.Lock()
		s.active++
		s.mu.Unlock()
		pages, err := s.cfg.Scanner.Scan(r.Context(), job.req)
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
		if err != nil {
			job.completed = true
			s.cfg.Logger.Printf("escl: scan job %s failed: %v", job.id, err)
			http.Error(w, fmt.Sprintf("scan failed: %v", err), http.StatusServiceUnavailable)
			return
		}
		job.pages = pages
	}

	if job.nextPage >= len(job.pages) {
		job.completed = true
		http.NotFound(w, r)
		return
	}

	img := job.pages[job.nextPage]
	job.nextPage++
	if job.nextPage >= len(job.pages) {
		job.completed = true
	}

	var buf bytes.Buffer
	var err error
	if job.format == "image/png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92})
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("encode scan image: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", job.format)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
