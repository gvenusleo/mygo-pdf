package pdfium

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
)

// FontResolver optionally returns standalone TrueType (.ttf) font bytes for
// Unicode/CJK text rendering. Returning a non-nil error fails the text operation.
type FontResolver func(family, sample string) ([]byte, error)

func (e *Engine) wrapTextLines(doc *Document, font uintptr, size float32, text string, maxW float32) []string {
	var out []string
	if maxW <= size || e.objectBounds == nil || e.objDestroy == nil {
		for line := range strings.SplitSeq(text, "\n") {
			out = append(out, line)
		}
		return out
	}
	probe := e.createTextObj(doc.handle, font, size)
	if probe == 0 {
		for line := range strings.SplitSeq(text, "\n") {
			out = append(out, line)
		}
		return out
	}
	defer e.objDestroy(probe)

	measure := func(s string) float32 {
		if s == "" {
			return 0
		}
		u16 := encodeUTF16(s)
		e.textSetText(probe, &u16[0])
		var l, b, r, t float32
		if e.objectBounds(probe, &l, &b, &r, &t) == 0 {
			return 0
		}
		return r - l
	}

	for para := range strings.SplitSeq(text, "\n") {
		if para == "" || measure(para) <= maxW {
			out = append(out, para)
			continue
		}
		out = append(out, wrapParagraph(para, maxW, measure)...)
	}
	return out
}

func wrapParagraph(para string, maxW float32, measure func(string) float32) []string {
	runes := []rune(para)
	var lines []string
	start := 0
	for start < len(runes) {
		if start > 0 && measure(string(runes[start:])) <= maxW {
			lines = append(lines, string(runes[start:]))
			break
		}
		lo, hi := start+1, len(runes)
		best := lo
		for lo <= hi {
			mid := lo + (hi-lo)/2
			if measure(string(runes[start:mid])) <= maxW {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if best < len(runes) {
			if isBoundaryAt(runes, best) {
				lines = append(lines, strings.TrimRight(string(runes[start:best]), " \t"))
				start = skipLeadingSpaces(runes, best)
				continue
			}
			if cut := lastBreakIndex(runes[start:best]); cut > 0 {
				lines = append(lines, strings.TrimRight(string(runes[start:start+cut]), " \t"))
				start = skipLeadingSpaces(runes, start+cut)
				continue
			}
		}
		lines = append(lines, string(runes[start:best]))
		start = best
	}
	return lines
}

func isBoundaryAt(runes []rune, idx int) bool {
	if idx <= 0 || idx >= len(runes) {
		return true
	}
	return runes[idx] == ' ' || runes[idx] == '\t' || isCJKBreakRune(runes[idx]) || isCJKBreakRune(runes[idx-1])
}

func skipLeadingSpaces(runes []rune, idx int) int {
	for idx < len(runes) && (runes[idx] == ' ' || runes[idx] == '\t') {
		idx++
	}
	return idx
}

// lastBreakIndex returns the rightmost preferred wrap index within runes,
// accepting whitespace or CJK ideograph boundaries so Latin words stay intact
// without wrapping prematurely before trailing CJK text.
func lastBreakIndex(runes []rune) int {
	for i := len(runes) - 1; i > 0; i-- {
		if runes[i] == ' ' || runes[i] == '\t' || isCJKBreakRune(runes[i]) || isCJKBreakRune(runes[i-1]) {
			return i
		}
	}
	return 0
}

func isCJKBreakRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r)
}

func (e *Engine) transformForPageRotation(obj uintptr, rotation int, px, py float64) {
	switch rotation & 3 {
	case 1:
		e.objTransform(obj, 0, 1, -1, 0, px, py)
	case 2:
		e.objTransform(obj, -1, 0, 0, -1, px, py)
	case 3:
		e.objTransform(obj, 0, -1, 1, 0, px, py)
	default:
		e.objTransform(obj, 1, 0, 0, 1, px, py)
	}
}

// resolveFontBytes runs the host FontResolver outside mu so disk I/O never blocks PDFium.
func resolveFontBytes(family, sample string, resolver FontResolver) ([]byte, error) {
	if resolver == nil || (family == "" && !hasNonASCII(sample)) {
		return nil, nil
	}
	data, err := resolver(family, sample)
	if err != nil {
		return nil, fmt.Errorf("resolve font %q: %w", family, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if err := validateTrueTypeFont(data); err != nil {
		return nil, err
	}
	return data, nil
}

// validateTrueTypeFont verifies that data is a standalone TrueType sfnt stream
// compatible with FPDFText_LoadFont(..., FPDF_FONT_TRUETYPE, cid=true).
func validateTrueTypeFont(data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("%w: font data too short", ErrUnsupported)
	}
	tag := binary.BigEndian.Uint32(data[:4])
	switch tag {
	case 0x74746366: // 'ttcf' TrueType Collection (.ttc)
		return fmt.Errorf("%w: TrueType collection (.ttc) fonts are not supported by PDFium; supply a standalone .ttf font", ErrUnsupported)
	case 0x4F54544F: // 'OTTO' CFF-based OpenType (.otf)
		return fmt.Errorf("%w: CFF OpenType (.otf) fonts are not supported by FPDF_FONT_TRUETYPE; supply a standalone .ttf font", ErrUnsupported)
	case 0x00010000, 0x74727565: // TrueType / Apple 'true'
		return nil
	default:
		return fmt.Errorf("%w: unrecognized TrueType font header 0x%08x", ErrUnsupported, tag)
	}
}

// loadCachedTextFont caches loaded FPDF_FONT handles per document so repeated
// FreeText / InsertText edits reuse one embedded font object instead of
// duplicating multi-megabyte CJK fonts on every edit.
func (e *Engine) loadCachedTextFont(doc *Document, fontData []byte) (uintptr, error) {
	var key [32]byte
	if len(fontData) > 0 {
		key = sha256.Sum256(fontData)
	}
	if doc.fonts != nil {
		if cached, ok := doc.fonts[key]; ok && cached != 0 {
			return cached, nil
		}
	}
	var font uintptr
	if len(fontData) > 0 {
		if e.loadFont == nil {
			return 0, fmt.Errorf("%w: FPDFText_LoadFont unavailable", ErrUnsupported)
		}
		font = e.loadFont(doc.handle, &fontData[0], uint32(len(fontData)), fontTrueType, 1)
		if font == 0 {
			return 0, fmt.Errorf("PDFium failed to load TrueType font")
		}
	} else if e.loadStandardFont != nil {
		name := cString("Helvetica")
		font = e.loadStandardFont(doc.handle, &name[0])
		if font == 0 {
			return 0, fmt.Errorf("PDFium failed to load standard Helvetica font")
		}
	} else {
		return 0, fmt.Errorf("%w: PDFium font loading unavailable", ErrUnsupported)
	}
	if doc.fonts == nil {
		doc.fonts = make(map[[32]byte]uintptr)
	}
	doc.fonts[key] = font
	return font, nil
}

func readUTF16String(query func(*uint16, cLong) cLong) string {
	n := query(nil, 0)
	if n <= 2 {
		return ""
	}
	buf := make([]uint16, n/2)
	query(&buf[0], n)
	return utf16Text(buf)
}

func cString(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func encodeUTF16(s string) []uint16 {
	u := utf16.Encode([]rune(s))
	return append(u, 0)
}

func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}
