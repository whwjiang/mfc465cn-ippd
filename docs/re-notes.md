# Brother MFC-465CN Clean-Room Engineering Notes

Summary of verified device geometry, resolution modes, and clean-room interoperability invariants for the Brother MFC-465CN multifunction printer/scanner.

---

## Print Geometry & Rasterization Modes

### Resolution & Printable Area (`600 DPI` Plain Paper / Normal)
| Paper Size | Physical Size | PPD ImageableArea (72 DPI pt) | Printable Area @ 600 DPI (px) | 2bpp Line Width |
|---|---|---|---|---|
| **US Letter** | `8.5" × 11.0"` (`215.9 × 279.4 mm`) | `9 9 603 783` | `4860 × 6360` | `1216` bytes (`0x04C0`) |
| **A4** | `210 × 297 mm` (`8.27" × 11.69"`) | `9 9 586 833` | `4720 × 6780` | `1180` bytes (`0x049C`) |

### Supported Input Resolutions (Host Print Modes)
| Quality | Input DPI | Target Scope |
|---|---|---|
| Draft | `150 DPI` | Deferred |
| Fast Normal | `300 DPI` | Deferred |
| **Normal** | **`600 DPI`** | **Supported (Mono & Color)** |
| Fine / Photo / Highest | `600 DPI` | Deferred |

---

## Verified Print Wire Invariants

- **Preamble & Reset:** `3328` zero bytes (`13 × 256`), enter inkjet mode (`ESC | 01 00 09`), reset (`ESC @`).
- **2-Bit Multi-Droplet Mode:** Plain Paper / Normal uses `I '0'` (2bpp Monochrome) and `I '1'` (2bpp Color), 4 pixels per byte MSB-first (`(b >> (6 - 2*(x%4))) & 0x03`), with line width `((W + 7) / 8) * 2`.
- **4-Pass 93-Nozzle Interlace Bijection:** Each pass advances vertically by `93` dots at 600 DPI (`3720 / 24000"` = `F 88 0E`). For cumulative position `pos600 = total_feed_24000 / 40` and nozzle `n ∈ [0..92]`:
  - `y_K   = pos600 - 372 + 4*n + 3`
  - `y_CMY = pos600 - 372 + 4*n + 1` (CMY nozzle rows are offset 2 dots above K)
- **Color Slot Order:** Inside each 372-slot Color band, nozzle `n` occupies `4*n + {0=C, 1=M, 2=Y, 3=K}`.
- **Compression (`M 0x06`):** Literal runs (`op < 0x80`, copy `op+1` bytes) and 1-, 2-, or 4-byte pattern repeats (`op >= 0x80`, `patLen = (op&3)+1`, `rep = ((op>>2)&0x1F)+1`).
- **Multi-Page Framing:** Pages end with `0x0C` (`FF`) followed directly by `ESC | 01 00 09` and the next page's setup header. A single `ESC @` closes the job after the final page.

---

## Verified Network Scan Invariants (`TCP :54921`)

- **Transport:** TCP port `54921`, greeting banner `+OK 200 ...`.
- **Session Flow:** Dimension query (`ESC I`) → scan start (`ESC X`, with short `\x1bX\n\x80` for subsequent ADF pages) → framed `[hdr u8][len u16 LE][payload]` scanlines → status marker (`0x80` end-of-page, `0x81` end-of-document, `0x84` canceled, `0x85` no document) → clean quit (`\x1bQ\n\x80`).
- **Color Encoding (`CGRAY`):** Streams 3 uncompressed scanline packets per row in `(Cr, Y, Cb)` order, decoded to RGB using ITU-R BT.601 coefficients (`1.402`, `-0.34414`, `-0.71414`, `1.772`).
- **Grayscale / Compression (`RLENGTH`):** Packet headers with bit `0x02` set use standard TIFF PackBits compression (`b < 0x80` literal `b+1` bytes, `b == 0x80` no-op, `b > 0x80` repeat next byte `257-b` times).
