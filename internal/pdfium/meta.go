package pdfium

import (
	"context"
	"fmt"
)

// DocumentMetadata holds standard PDF /Info dictionary fields read via FPDF_GetMetaText.
type DocumentMetadata struct {
	Title        string
	Author       string
	Subject      string
	Keywords     string
	Creator      string
	Producer     string
	CreationDate string
	ModDate      string
}

// ReadMetadata reads the document's standard /Info metadata fields.
func (e *Engine) ReadMetadata(ctx context.Context, doc *Document) (meta DocumentMetadata, err error) {
	if doc == nil {
		return DocumentMetadata{}, ErrInvalidPDF
	}
	if e.getMetaText == nil {
		return DocumentMetadata{}, fmt.Errorf("%w: PDFium metadata reading unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return DocumentMetadata{}, ErrInvalidPDF
	}
	if err = ctx.Err(); err != nil {
		return DocumentMetadata{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			meta, err = DocumentMetadata{}, readErr
		}
	}()
	meta = DocumentMetadata{
		Title:        e.metaText(doc.handle, "Title"),
		Author:       e.metaText(doc.handle, "Author"),
		Subject:      e.metaText(doc.handle, "Subject"),
		Keywords:     e.metaText(doc.handle, "Keywords"),
		Creator:      e.metaText(doc.handle, "Creator"),
		Producer:     e.metaText(doc.handle, "Producer"),
		CreationDate: e.metaText(doc.handle, "CreationDate"),
		ModDate:      e.metaText(doc.handle, "ModDate"),
	}
	return meta, nil
}

func (e *Engine) metaText(handle uintptr, tag string) string {
	k := cString(tag)
	return readUTF16String(func(buf *uint16, n cLong) cLong {
		return e.getMetaText(handle, &k[0], buf, n)
	})
}
