# Brother MFC-465CN Native macOS Driver & Local IPP/eSCL Server

A single, zero-dependency, pure-Go (`CGO_ENABLED=0`) native Apple Silicon (`darwin/arm64`) daemon (`mfc465cn-ippd`) that revives the legacy **Brother MFC-465CN** Ethernet multifunction printer/scanner on **macOS 27+** — with **no** Docker/VM, **no** Rosetta 2, **no** Homebrew, and **no** legacy PPD/CUPS filters.

```text
macOS Print Dialog (AirPrint / IPP Everywhere) ──► ipp://127.0.0.1:8631/ipp/print
macOS Image Capture / Preview (AirScan / eSCL) ──► http://127.0.0.1:8631/eSCL/...
                                                         │
                                              mfc465cn-ippd (pure Go)
                                                         │
                                     TCP :9100 (Print) ──┴── TCP :54921 (Scan)
                                                         ▼
                                            Brother MFC-465CN (Ethernet)
```

---

## Features
- **Driverless AirPrint (IPP Everywhere 2.0):** Accepts `image/pwg-raster` and `image/urf` (Apple Raster), plus `image/jpeg` and `image/png` — macOS renders PDFs/documents natively with zero Ghostscript or Poppler dependency on your Mac.
- **Clean-Room MFC-465CN Print Engine:** Plain Paper / Normal at `600 × 600 DPI` (Monochrome & Color, US Letter & A4), 2-bit multi-droplet Floyd-Steinberg halftoning, 4-pass 93-nozzle interlace weave, `M 0x06` wire compression, streaming `< 1 MB` per page.
- **Driverless AirScan (eSCL 2.63):** Translates macOS Image Capture / Preview scan requests to Brother `brscan2` over TCP `:54921` (flatbed platen & ADF, Color / Grayscale / B&W, JPEG & PNG).
- **Native macOS Bonjour Discovery:** Automatically registers `_ipp._tcp` and `_uscan._tcp` via macOS's built-in `/usr/bin/dns-sd` so both the printer and scanner appear automatically.
- **Raw TCP `:9100` + LPD `:515` (`BINARY_P1`)** transport support.

---

## Installing on macOS (Apple Silicon `arm64`)

### 1. Cross-Compile from Linux (or build directly on macOS)
```bash
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/mfc465cn-ippd ./cmd/mfc465cn-ippd
```

### 2. Install Binary & LaunchAgent on your Mac
From the repository root on your Mac (or after copying `dist/mfc465cn-ippd` and `packaging/macos/com.local.mfc465cn-ippd.plist` while keeping those relative paths), run the following commands to install the binary, configure the LaunchAgent, and start the background service (starts automatically on login, ~5–15 MB idle RAM):

```bash
sudo mkdir -p /usr/local/bin
sudo cp ./dist/mfc465cn-ippd /usr/local/bin/mfc465cn-ippd
sudo chmod 755 /usr/local/bin/mfc465cn-ippd

mkdir -p ~/Library/LaunchAgents
sed 's/REPLACE_WITH_PRINTER_IP/192.168.1.30/' ./packaging/macos/com.local.mfc465cn-ippd.plist \
  > ~/Library/LaunchAgents/com.local.mfc465cn-ippd.plist

launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.local.mfc465cn-ippd.plist
```

> **Note on `REPLACE_WITH_PRINTER_IP`:** `REPLACE_WITH_PRINTER_IP` is the literal placeholder token inside the template `packaging/macos/com.local.mfc465cn-ippd.plist` (passed to the `--printer` flag). Leave `REPLACE_WITH_PRINTER_IP` unchanged in the `sed` command above, and only replace the IP address (`192.168.1.30`) with your MFC-465CN's LAN IP address (or `host:port`).

*(To use LPD port 515 instead of raw TCP 9100, add `<string>--protocol</string><string>lpd</string>` to `ProgramArguments`.)*

### 3. Add the Printer & Scanner in macOS 27
- **Option A — System Settings (Bonjour auto-discovery):**
  1. Open **System Settings → Printers & Scanners → Add Printer, Scanner, or Fax…**
  2. Select **Brother MFC-465CN** (Bonjour AirPrint / AirScan) and click **Add**.
- **Option B — One-command CLI (`lpadmin`):**
  ```bash
  lpadmin -p Brother_MFC465CN -E \
    -v ipp://127.0.0.1:8631/ipp/print \
    -m everywhere
  ```
- **Scanning:** Open **Image Capture** or **Preview → File → Import from Scanner** and select **Brother MFC-465CN**.

### 4. Quick Direct Print Test (Optional, Bypasses IPP)
```bash
# Monochrome calibration sheet over TCP :9100
/usr/local/bin/mfc465cn-ippd print-raw --self-test --mode mono --printer 192.168.1.50

# Color calibration sheet or any PNG/JPEG
/usr/local/bin/mfc465cn-ippd print-raw --self-test --mode color --printer 192.168.1.50
/usr/local/bin/mfc465cn-ippd print-raw --mode color --fit --printer 192.168.1.50 photo.png
```

### Managing the LaunchAgent
```bash
# View logs
tail -f /tmp/mfc465cn-ippd.log

# Stop & unload
launchctl bootout "gui/$(id -u)" ~/Library/LaunchAgents/com.local.mfc465cn-ippd.plist
```

---

## Development & Verification (Inside Linux Devcontainer)

### Run All Unit & Differential Oracle Tests
```bash
go test -v ./...
```
- `internal/brother` — `M 0x06` compression round-trip, 4-pass 93-nozzle interlace bijection, encoder fixtures, and live differential comparisons against Brother's 32-bit `brmfc465cnfilter` oracle (when extracted in `drivers/extracted/`).
- `internal/raster` — PWG Raster & Apple URF streaming decoders verified against Ghostscript (`pwgraster`, `appleraster`).
- `internal/ipp` — IPP/2.0 codec, `Get-Printer-Attributes`, `Validate-Job`, `Print-Job`, `Create-Job`/`Send-Document`, `Cancel-Job`, and end-to-end mock TCP `:9100` → `prndump` verification.
- `internal/scan` & `internal/escl` — Brother `brscan2` TCP `54921` client (Cr/Y/Cb color & PackBits grayscale) and AirScan eSCL 2.63 XML/JPEG/PNG endpoints.
- `internal/transport` — Raw TCP `:9100` and RFC 1179 LPD `:515` senders.

### Debug & Visualize `.prn` Wire Streams (`prndump`)
```bash
go run ./cmd/prndump -o decoded.png --planes job.prn
```

### Protocol Documentation
- [docs/protocol.md](docs/protocol.md) — Clean-room MFC-465CN print & network scan wire protocol specification.
- [docs/re-notes.md](docs/re-notes.md) — Clean-room device geometry and protocol interoperability notes.

---

## Disclaimer & License

This is an independent, unofficial open-source project created solely for hardware interoperability with user-owned devices. It is **not** affiliated with, endorsed by, or sponsored by Brother Industries, Ltd. or Apple Inc. "Brother" and "MFC-465CN" are trademarks of Brother Industries, Ltd.; "macOS", "Apple Silicon", "AirPrint", "AirScan", and "Bonjour" are trademarks of Apple Inc.

Released under the [MIT License](LICENSE).
