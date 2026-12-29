package pdf

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// MaxPDFBytes is the maximum size of a PDF passed to a viewer load method.
const MaxPDFBytes = pdfium.MaxPDFBytes

var (
	// ErrUnsupported indicates an unsupported platform or a feature missing from PDFium.
	ErrUnsupported = pdfium.ErrUnsupported
	// ErrLibrary indicates that the viewer could not locate or load PDFium.
	ErrLibrary = pdfium.ErrLibrary
	// ErrInvalidPDF indicates that the input could not be loaded as a PDF.
	ErrInvalidPDF = pdfium.ErrInvalidPDF
	// ErrPassword indicates that a required password is missing or incorrect.
	// Use [errors.Is] to detect it and retry with [LoadOptions.Password].
	ErrPassword = pdfium.ErrPassword
	// ErrLimit indicates that a PDF exceeds the input size or page count limit.
	ErrLimit = pdfium.ErrLimit
	// ErrNotEditable indicates that editing is disabled or no document is displayed.
	ErrNotEditable = errors.New("viewer editing is disabled or no document is loaded")
	// ErrDocumentClosed indicates that a pending document request was superseded
	// by a document replacement, Clear, or viewer closure.
	ErrDocumentClosed = errors.New("document was closed or replaced")
	// ErrPermission indicates that the PDF permissions disallow the requested edit.
	ErrPermission = pdfium.ErrPermission
	// ErrInvalidPage indicates a page number outside the document's bounds.
	ErrInvalidPage = pdfium.ErrInvalidPage
	// ErrNotFound indicates that a referenced annotation or form field does not exist.
	ErrNotFound = pdfium.ErrNotFound
)

type (
	engine    = pdfium.Engine
	document  = pdfium.Document
	pageSize  = render.PageSize
	pageLink  = pdfium.Link
	geometry  = pdfium.Geometry
	textPoint = pdfium.TextPoint
	textRange = pdfium.TextRange
	rasterKey = render.Key
)

type pageFrame struct {
	key        rasterKey
	bitmap     *ui.Bitmap
	pixels     *image.RGBA
	solid      bool
	solidColor s.Color
}

// detectSolidRGBA reports whether every pixel in pix shares the same opaque RGBA
// value. Matching tiles are painted as solid fills without allocating a GPU
// texture or consuming tile cache bytes.
func detectSolidRGBA(pix []byte) (s.Color, bool) {
	if len(pix) < 4 || len(pix)%4 != 0 || pix[3] != 0xff {
		return s.Color{}, false
	}
	// Compare at a 32-byte stride so SIMD memequal loads stay aligned on arm64 and amd64.
	stride := min(32, len(pix))
	for i := 4; i < stride; i += 4 {
		if pix[i] != pix[0] || pix[i+1] != pix[1] || pix[i+2] != pix[2] || pix[i+3] != pix[3] {
			return s.Color{}, false
		}
	}
	if len(pix) > stride && !bytes.Equal(pix[stride:], pix[:len(pix)-stride]) {
		return s.Color{}, false
	}
	return s.RGB(pix[0], pix[1], pix[2]), true
}

func resourceEngine(path string) (*engine, error) {
	name, err := pdfium.LibraryName()
	if err != nil {
		return nil, err
	}
	if path == "" {
		dir, err := mygo.App.Path(mygo.PathResources)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrLibrary, err)
		}
		path = filepath.Join(dir, name)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			// Older packages stored the library under a dedicated subdirectory.
			fallback := filepath.Join(dir, "pdfium", name)
			if _, err := os.Stat(fallback); err == nil {
				path = fallback
			}
		}
	}
	return pdfium.LoadEngine(path)
}
