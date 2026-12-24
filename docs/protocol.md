# Brother MFC-465CN Wire Protocol Specification (Clean-Room)

Complete wire-level specification for **Plain Paper / Normal** printing (Monochrome and Color, US Letter and A4) on the Brother MFC-465CN color inkjet printer over raw TCP (`:9100`) or LPD (`:515`).

---

## 1. Print Geometry & Resolution

| Parameter | US Letter | A4 |
|---|---|---|
| Physical media size | `8.5" × 11.0"` (`215.9 × 279.4 mm`) | `210 × 297 mm` (`8.27" × 11.69"`) |
| Paper code (`s` command) | `0x00` | `0x01` |
| Input raster resolution | `600 × 600 DPI` | `600 × 600 DPI` |
| Printable pixel dimensions (`W × H`) | `4860 × 6360 px` | `4720 × 6780 px` |
| PPD `ImageableArea` (72 DPI pt) | `9 9 603 783` | `9 9 586 833` |
| Wire margins (`S` command, 600 DPI dots) | `L=116, R=115, T=132, B=133` | `L=116, R=113, T=132, B=130` |
| Raster line byte width (`w` command) | `1216` bytes (`0x04C0`) | `1180` bytes (`0x049C`) |
| Total head-advance passes per page | `72` (`floor(6360/93) + 4`) | `76` (`floor(6780/93) + 4`) |

### Line Byte Width Formula
In 2-bit-per-pixel (4-level droplet) mode, lines are padded to an 8-pixel (2-byte) boundary:
```text
width_bytes = ((W + 7) / 8) * 2
```
- Letter: `((4860 + 7) / 8) * 2 = 608 * 2 = 1216` bytes (`4864` 2-bit pixels; rightmost 4 pixels are zero padding).
- A4: `((4720 + 7) / 8) * 2 = 590 * 2 = 1180` bytes (`4720` 2-bit pixels).

---

## 2. Job & Page Framing

All multi-byte integers are **little-endian**.

```text
[Job Preamble]           (once per job)
  3328 × 0x00            13 × 256-byte null flush/sync blocks
  1B 7C 01 00 09         Enter Brother IJ raster mode
  1B 40                  Printer reset (ESC @)

[Page 1..N]              (repeated for each page)
  1B 7C 01 00 09         Enter Brother IJ raster mode
  52 02 02               R: Resolution mode (600×600 Normal)
  49 <mode>              I: Color/bit-depth mode ('0'=0x30 2bpp Mono, '1'=0x31 2bpp Color)
  4D 06                  M: Compression mode 6 (4-byte-aware RLE/literal)
  44 <bidir>             D: Bi-directional printing (0x00=ON, 0xFF=OFF)
  4E 04 00               N: Paper thickness / sub-mode (0x00=Regular)
  4E 05 00               N: Media type (0x00=Plain Paper)
  50 80 01 5D            P: Printhead nozzle configuration (start=1, count=93=0x5D)
  54 03                  T: Paper tray / source (0x03=Auto)
  73 <paper>             s: Paper size code (0x00=Letter, 0x01=A4)
  53 <L16><R16><T16><B16> S: Page margins in 600 DPI dots (4 × uint16 LE)
  59 00 00               Y: Vertical origin offset (0)
  58 00 00               X: Horizontal origin offset (0)
  49 <mode>              I: Active band color/bit-depth mode ('0' or '1')
  77 <width_bytes16>     w: Uncompressed raster line width in bytes (uint16 LE)

  [Pass 1..P]            (72 passes for Letter, 76 for A4)
    46 88 0E             F: Feed paper 3720 units (3720 / 24000" = 93 / 600")
    (If pass contains at least one non-empty nozzle line:)
      69 E1              i: Start interlaced raster band
      72 00 00           r: Right-edge pixel trim (uint16 LE, 0 = full width)
      4C <byte_len32>    L: Band payload length in bytes (uint32 LE)
      <band_payload>     93 nozzle slots (Mono) or 372 nozzle×plane slots (Color)

  0C                     FF: Form feed (eject page)

[Job Trailer]            (once after the last page's FF)
  1B 40                  Printer reset (ESC @)
```

> Note: The reference filter emits redundant `49 <mode>` (`I`) commands periodically between passes (once per 512-row input chunk); parsers must accept `I` anywhere between passes.

---

## 3. Command Reference Table

| Opcode | Hex | Length | Arguments | Description |
|---|---|---|---|---|
| `ESC \|` | `1B 7C` | 5 | `01 00 09` | Switch into Brother inkjet raster command mode |
| `ESC @` | `1B 40` | 2 | — | Reset printer (job start and job end) |
| `FF` | `0C` | 1 | — | Form feed / eject current page |
| `R` | `52` | 3 | `u8 x_code, u8 y_code` | Print resolution (`02 02` = 600×600 Normal Plain) |
| `I` | `49` | 2 | `u8 mode` | Ink/bit-depth mode: `0x30` (`'0'`) = 2bpp Mono (K), `0x31` (`'1'`) = 2bpp Color (CMYK); (`0x00`/`0x10` = 1bpp Mono/Color) |
| `M` | `4D` | 2 | `u8 comp` | Compression algorithm (`0x06` = 4-byte RLE/literal, `0x07` = PackBits, `0x08` = Zero-skip) |
| `D` | `44` | 2 | `u8 flag` | Bi-directional print (`0x00` = ON, `0xFF` = OFF) |
| `N` | `4E` | 3 | `u8 key, u8 val` | Media attributes (`04 00` = Regular thickness, `05 00` = Plain Paper) |
| `P` | `50` | 4 | `80, u8 start, u8 count` | Active nozzle window (`80 01 5D` = 93 nozzles starting at 1) |
| `T` | `54` | 2 | `u8 tray` | Input tray (`0x01` = Tray 1, `0x02` = Tray 2, `0x03` = Auto) |
| `s` | `73` | 2 or 4 | `u8 code` (or `FF, u16 len`) | Media size (`0x00` = Letter, `0x01` = A4; `0xFF` followed by uint16 LE custom length) |
| `S` | `53` | 9 | `4 × u16 LE` | Margins in 600 DPI dots: `left, right, top, bottom` |
| `Y` | `59` | 3 | `u16 LE` | Vertical start offset (`0x0000`) |
| `X` | `58` | 3 | `u16 LE` | Horizontal start offset (`0x0000`) |
| `w` | `77` | 3 | `u16 LE` | Uncompressed raster line width in bytes (`1216` Letter, `1180` A4) |
| `F` | `46` | 3 | `u16 LE` | Advance paper vertically in `1/24000"` units (`0x0E88` = `3720` = 93 lines @ 600 DPI; max `0x7FFF` per command) |
| `i` | `69` | 2 | `E1` | Begin raster band data sequence |
| `r` | `72` | 3 | `u16 LE` | Right-side zero-trim count in pixels (`0x0000` for full width) |
| `L` | `4C` | `5 + len` | `u32 LE len`, `u8[len]` | Band raster payload containing compressed nozzle lines |

---

## 4. Raster Band Payload & 4-Pass Interlace Geometry

The MFC-465CN printhead has **93 active nozzles** (`0..92`) per color channel spaced at `150 DPI` (`4` vertical dots apart at `600 DPI`, spanning `93 × 4 = 372` dots). To achieve `600 DPI` vertical resolution, the printer uses a **4-pass interlace weave** advancing `93` dots (`3720 / 24000"`) per pass (`gcd(93, 4) = 1`, so `93 ≡ 1 mod 4`).

### Band Slot Layout (`L` payload)
Inside each `L` payload, slots appear sequentially from nozzle `0` to nozzle `92`:
- **Monochrome (`I '0'`):** `93` slots total — slot `n` is nozzle `n` of the **K** plane.
- **Color (`I '1'`):** `372` slots total (`93 × 4`) — for each nozzle `n = 0..92`, four plane slots appear in exact order:
  - `4*n + 0` → **Cyan (C)**
  - `4*n + 1` → **Magenta (M)**
  - `4*n + 2` → **Yellow (Y)**
  - `4*n + 3` → **Black (K)**

Each slot is encoded as either:
- **`0x5A` (`'Z'`)** (1 byte): Empty (all-zero) nozzle line.
- **`0x47` (`'G'`) + `u16 LE comp_len` + `u8[comp_len]`**: Compressed nozzle line decompressing to `width_bytes` bytes.

### Exact Nozzle-to-Page Coordinate Mapping
Let `pos600 = total_feed_24000 / 40` be the cumulative vertical paper position in 600-DPI scanlines after the `F` command(s) preceding the band (`pos600 = 93 * pass_num` for `pass_num = 1, 2, ..., P`).

For nozzle `n ∈ [0, 92]`:
```text
y_K(pos600, n)   = pos600 - 372 + 4*n + 3      (Black plane, and all lines in Mono mode)
y_CMY(pos600, n) = pos600 - 372 + 4*n + 1      (Cyan, Magenta, Yellow planes)
```
*(The C/M/Y nozzle rows are physically offset by 2 dots @ 600 DPI above the K nozzle row.)*

Equivalently, for **encoding** a 600-DPI image of height `H`:
- For pass `pass_num = 1 .. floor(H / 93) + 4` (`pos600 = 93 * pass_num`):
  - For each nozzle `n = 0 .. 92`:
    - `y_cmy = pos600 - 372 + 4*n + 1` → if `0 <= y_cmy < H`, populate C, M, Y slots from scanline `y_cmy`; else emit `'Z'`.
    - `y_k   = pos600 - 372 + 4*n + 3` → if `0 <= y_k < H`, populate K slot from scanline `y_k`; else emit `'Z'`.
  - If all slots in the band are `'Z'`, omit `i`, `r`, and `L` entirely (emit only `F 88 0E`).

### Verification of Bijection
- At `y = 0`:
  - `K`: `pos600 = 93` (`pass 1`), `n = 69` → `93 - 372 + 276 + 3 = 0`.
  - `CMY`: `pos600 = 279` (`pass 3`), `n = 23` → `279 - 372 + 92 + 1 = 0`.
- At `y = 6359` (last row of Letter):
  - `K`: `pos600 = 6696` (`pass 72`), `n = 8` → `6696 - 372 + 32 + 3 = 6359`.
  - `CMY`: `pos600 = 6510` (`pass 70`), `n = 55` → `6510 - 372 + 220 + 1 = 6359`.
- Every scanline `y ∈ [0, H-1]` is printed **exactly once** per ink plane.

---

## 5. Pixel Packing (2 Bits Per Pixel)

In `I '0'` (Mono) and `I '1'` (Color) modes, each raster line has `width_bytes` bytes encoding `4 * width_bytes` pixels, **MSB-first** (leftmost pixel in bits 7..6):

```text
Byte b = raw[x / 4]
Pixel value (0..3) = (b >> (6 - 2 * (x % 4))) & 0x03
```

| 2-bit Value | Meaning |
|---|---|
| `00` (`0`) | No ink (white) |
| `01` (`1`) | Small droplet |
| `10` (`2`) | Medium droplet |
| `11` (`3`) | Large droplet (full density) |

---

## 6. Compression Algorithm (`M 0x06`)

Each `'G'` packet body is a sequence of opcode-prefixed tokens decompressing to `width_bytes` bytes:

- **Literal run (`op < 0x80`, bit 7 = `0`):**
  - `count = op + 1` (`1 .. 128` bytes).
  - Copy the next `count` bytes directly to output.
- **Pattern repeat (`op >= 0x80`, bit 7 = `1`):**
  - `pattern_len = (op & 0x03) + 1` (`1`, `2`, `3`, or `4` bytes).
  - `repeat_count = ((op >> 2) & 0x1F) + 1` (`1 .. 32` repetitions).
  - Read `pattern_len` bytes and emit them `repeat_count` times (`pattern_len * repeat_count` output bytes; up to `128` bytes per token via `0xFF` + 4 bytes).

### Reference Decoder Pseudocode
```text
while pos < len(compressed):
    op = compressed[pos]; pos += 1
    if op < 0x80:
        n = op + 1
        out.append(compressed[pos : pos + n])
        pos += n
    else:
        plen = (op & 0x03) + 1
        rep  = ((op >> 2) & 0x1F) + 1
        pat  = compressed[pos : pos + plen]
        pos += plen
        for _ in range(rep):
            out.append(pat)
```

---

## 7. Network Scanner Protocol (`brscan2`, TCP Port `54921`)

The MFC-465CN (Brother `brscan2` Model Type `12`, USB PID `0x01D7`) exposes its flatbed platen and simplex ADF scanner over **TCP port `54921`**.

### Session Handshake
1. Connect to `<printer-ip>:54921`.
2. Scanner immediately sends an ASCII status banner terminated by `\r\n`:
   - Ready: `+OK 200 : Ready to use`
   - Busy/Error: `-NG 401 : Scanner is busy`

### Capability / Dimension Query (`ESC I`)
Client sends:
```text
1B 49 0A
R=<xDPI>,<yDPI>\n
M=<mode>\n
80
```
where `<mode>` is `CGRAY` (24-bit color), `GRAY64` (8-bit grayscale), or `TEXT` (1-bit B&W).

Scanner responds with a 2-byte header `[status, len]` followed by `len` ASCII bytes:
```text
<xDPI>,<yDPI>,<mediaType>,<width_0.1mm>,<width_px>,<height_0.1mm>,<height_px>\0
```

### Start Scan (`ESC X`)
For page 1, client sends:
```text
1B 58 0A
R=<xDPI>,<yDPI>\n
M=<mode>\n
C=<NONE|RLENGTH>\n
B=<brightness 0..100>\n
N=<contrast 0..100>\n
U=OFF\n
P=OFF\n
A=<x0>,<y0>,<width_px>,<height_px>\n
80
```
For subsequent ADF pages (after a `0x80` end-of-page marker), send `\x1bX\n\x80`. To abort or close cleanly, send `\x1bR` (cancel) or `\x1bQ\n\x80` (quit).

### Framed Scan Data Packets
Each packet begins with a 1-byte header `H`:
- `H == 0x00`: 1-byte keepalive/padding (ignore).
- `H >= 0x80`: 1-byte page/session status marker:
  - `0x80`: End of page (more ADF pages may follow)
  - `0x81`: End of document (no more pages)
  - `0x84`: Canceled
  - `0x85`: No document / ADF empty
- `0x01 <= H <= 0x7F`: Scanline data packet:
  - Followed by `uint16 LE length` and `length` payload bytes.
  - Bit 1 (`H & 0x02 != 0`) indicates **TIFF PackBits (`RLENGTH`)** compression:
    - `b < 0x80`: literal copy of `b + 1` bytes
    - `b == 0x80`: no-op
    - `b > 0x80`: repeat next byte `257 - b` times
  - **Grayscale (`GRAY64`)**: 1 packet per scanline (8-bit luminance).
  - **Color (`CGRAY`, Model Type 12 / MFC-465CN)**: 3 packets per scanline (`C=NONE`) in exact **ITU-R BT.601 YCbCr** order `(Cr, Y, Cb)`:
    ```text
    R = Y + 1.402 * (Cr - 128)
    G = Y - 0.34414 * (Cb - 128) - 0.71414 * (Cr - 128)
    B = Y + 1.772 * (Cb - 128)
    ```

