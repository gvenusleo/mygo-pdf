package pdfium

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"unsafe"
)

// SaveOptions controls how PDFium serializes a document.
type SaveOptions struct {
	Incremental bool
	Version     int
}

const (
	saveFlagIncremental   cLong = 1
	saveFlagNoIncremental cLong = 2
)

// fileWrite matches PDFium's FPDF_FILEWRITE layout.
type fileWrite struct {
	version int32
	write   uintptr
}

type writeTarget struct {
	w   io.Writer
	ctx context.Context
	err error
}

// PDFium invokes writeBlock synchronously under the process-wide native gate,
// so a single active target owns the trampoline during each save call.
var (
	activeWrite *writeTarget
	fileWriter  = sync.OnceValue(func() uintptr { return newWriteCallback(writeBlock) })
)

func writeBlock(_ uintptr, data unsafe.Pointer, size cLong) uintptr {
	target := activeWrite
	if target == nil || target.err != nil {
		return 0
	}
	if target.ctx != nil && target.ctx.Err() != nil {
		target.err = target.ctx.Err()
		return 0
	}
	if size == 0 {
		return 1
	}
	buf := unsafe.Slice((*byte)(data), int(size))
	n, err := target.w.Write(buf)
	if err != nil {
		target.err = err
		return 0
	}
	if n != len(buf) {
		target.err = io.ErrShortWrite
		return 0
	}
	return 1
}

// Save serializes doc to w without modifying the underlying input source.
func (e *Engine) Save(ctx context.Context, doc *Document, w io.Writer, opts SaveOptions) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	if w == nil {
		return errors.New("save writer is nil")
	}
	if e.saveAsCopy == nil {
		return fmt.Errorf("%w: PDFium saving unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return ErrInvalidPDF
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Flush any idle page handle so pending edits are finalized before serialization.
	e.flushCachedPage(doc)
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	return e.saveHandle(ctx, doc, doc.handle, w, opts)
}

func (e *Engine) saveHandle(ctx context.Context, doc *Document, handle uintptr, w io.Writer, opts SaveOptions) error {
	target := &writeTarget{w: w, ctx: ctx}
	activeWrite = target
	defer func() { activeWrite = nil }()

	fw := fileWrite{version: 1, write: fileWriter()}
	var pinner runtime.Pinner
	pinner.Pin(&fw)
	defer pinner.Unpin()

	flags := saveFlagNoIncremental
	if opts.Incremental {
		flags = saveFlagIncremental
	}
	var ok int32
	if opts.Version > 0 && e.saveWithVersion != nil {
		ok = e.saveWithVersion(handle, &fw, flags, int32(opts.Version))
	} else {
		ok = e.saveAsCopy(handle, &fw, flags)
	}
	if target.err != nil {
		return target.err
	}
	if doc != nil && doc.source != nil && doc.source.err != nil {
		return doc.source.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ok == 0 {
		return errors.New("PDFium failed to save document")
	}
	return nil
}
