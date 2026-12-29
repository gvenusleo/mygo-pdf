package pdf

import (
	"context"

	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// DocumentMetadata holds standard PDF /Info dictionary fields.
// PDFium's C API exposes metadata reading only.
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

type metaJob struct {
	ctx      context.Context
	id       uint64
	document uint64
	finish   func(DocumentMetadata, error)
}

// ReadMetadata reads the current document's standard /Info metadata fields and
// invokes onResult on the window's UI thread. Once a non-zero request ID is
// returned, onResult is guaranteed to be called (with an error if canceled or
// superseded by a document change or viewer closure).
func (v *Viewer) ReadMetadata(ctx context.Context, onResult func(DocumentMetadata, error)) uint64 {
	if v == nil || v.closed || v.document == 0 || onResult == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}
	v.metaID++
	reqID, docID := v.metaID, v.document
	var delivered bool
	finish := func(meta DocumentMetadata, err error) {
		if delivered {
			return
		}
		delivered = true
		onResult(meta, err)
	}
	job := &metaJob{
		ctx:      ctx,
		id:       reqID,
		document: docID,
		finish: func(meta DocumentMetadata, err error) {
			v.publish(func() {
				finish(meta, err)
			})
		},
	}
	v.worker.submitMeta(job)
	return reqID
}

func (v *Viewer) readDocumentMetadata(e *engine, doc *document, job *metaJob) {
	if job.ctx.Err() != nil {
		job.finish(DocumentMetadata{}, job.ctx.Err())
		return
	}
	if doc == nil || doc.ID != job.document {
		job.finish(DocumentMetadata{}, ErrDocumentClosed)
		return
	}
	raw, err := e.ReadMetadata(job.ctx, doc)
	if err != nil {
		job.finish(DocumentMetadata{}, err)
		return
	}
	job.finish(fromPDFiumMetadata(raw), nil)
}

func fromPDFiumMetadata(m pdfium.DocumentMetadata) DocumentMetadata {
	return DocumentMetadata{
		Title:        m.Title,
		Author:       m.Author,
		Subject:      m.Subject,
		Keywords:     m.Keywords,
		Creator:      m.Creator,
		Producer:     m.Producer,
		CreationDate: m.CreationDate,
		ModDate:      m.ModDate,
	}
}
