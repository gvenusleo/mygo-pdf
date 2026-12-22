package pdf

import (
	"context"
	"slices"

	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
)

// FormFieldType classifies interactive AcroForm fields.
type FormFieldType uint8

const (
	FormFieldUnknown FormFieldType = iota
	FormFieldPushButton
	FormFieldCheckBox
	FormFieldRadioButton
	FormFieldComboBox
	FormFieldListBox
	FormFieldTextField
	FormFieldSignature
)

// FormField describes an AcroForm field on a 1-based page.
type FormField struct {
	Name     string
	Label    string
	Page     int
	Type     FormFieldType
	Rect     PageRect
	Value    string
	Checked  bool
	Options  []string
	Selected []int
	ReadOnly bool
}

// FormValue holds an update for an AcroForm field. Set Text for text fields,
// Checked for checkboxes/radio buttons, or OptionIndex for combo/list boxes.
type FormValue struct {
	Text        *string
	Checked     *bool
	OptionIndex *int
}

// ReadFormFields reads all interactive AcroForm fields on a 1-based page and
// delivers them to onResult on the window's UI thread.
func (e *Editor) ReadFormFields(ctx context.Context, page int, onResult func([]FormField, error)) uint64 {
	if onResult == nil {
		return 0
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return 0
	}
	orig, linked, cleanup := e.linkContext(ctx)
	if linked.Err() != nil {
		cleanup()
		return 0
	}
	e.nextReq++
	reqID, docID, rev := e.nextReq, e.v.document, e.v.pageRevision(idx)
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		run: func(eng *engine, doc *document) {
			defer cleanup()
			if linked.Err() != nil || doc == nil || doc.ID != docID {
				return
			}
			raw, err := eng.ListFormFields(linked, doc, idx)
			var list []FormField
			if err == nil {
				list = convertFormFields(raw)
			}
			e.v.deliver(orig, func() bool {
				if e.v.document != docID {
					return false
				}
				if err == nil && e.v.pageRevision(idx) == rev {
					e.formFields[idx] = slices.Clone(list)
					e.formReq[idx] = rev
				}
				onResult(list, err)
				return true
			})
		},
	})
	return reqID
}

// SetFormField updates an AcroForm field on a 1-based page with lossless undo support.
func (e *Editor) SetFormField(ctx context.Context, page int, name string, value FormValue) error {
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if name == "" {
		return ErrNotFound
	}
	pdfVal := pdfium.FormFieldValue{
		Text:        value.Text,
		Checked:     value.Checked,
		OptionIndex: value.OptionIndex,
	}
	e.submitMutation(ctx, e.v.document, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runSetFormField(ctx, eng, doc, idx, name, pdfVal)
	})
	return nil
}

func runSetFormField(ctx context.Context, eng *engine, doc *document, idx int, name string, val pdfium.FormFieldValue) (editOutcome, historyOp, error) {
	stashIDs, err := eng.StashPages(ctx, doc, []int{idx})
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash := false
	defer func() {
		if !keepStash {
			eng.DropStashedPages(doc, stashIDs)
		}
	}()
	if err := eng.SetFormField(ctx, doc, idx, name, val); err != nil {
		return editOutcome{}, historyOp{}, err
	}
	after, err := eng.ListFormFields(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	keepStash = true
	op := historyOp{
		stashIDs: stashIDs,
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if _, err := eng.RestoreStashedPages(ctx, doc, []int{idx}, stashIDs, true); err != nil {
				return editOutcome{}, err
			}
			restored, err := eng.ListFormFields(ctx, doc, idx)
			return formOutcome(idx, restored), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.SetFormField(ctx, doc, idx, name, val); err != nil {
				return editOutcome{}, err
			}
			reapplied, err := eng.ListFormFields(ctx, doc, idx)
			return formOutcome(idx, reapplied), err
		},
	}
	return formOutcome(idx, after), op, nil
}

func formOutcome(page int, raw []pdfium.FormField) editOutcome {
	return editOutcome{
		dirtyPages: []int{page},
		formFields: map[int][]FormField{page: convertFormFields(raw)},
	}
}

func (e *Editor) hitFormField(page int, pt PagePoint) (FormField, bool) {
	fields := e.formFields[page]
	for i := len(fields) - 1; i >= 0; i-- {
		f := fields[i]
		if f.ReadOnly {
			continue
		}
		if pt.X >= f.Rect.X && pt.X <= f.Rect.X+f.Rect.W &&
			pt.Y >= f.Rect.Y && pt.Y <= f.Rect.Y+f.Rect.H {
			return f, true
		}
	}
	return FormField{}, false
}

// ensureFormPreStash captures a lossless pre-edit snapshot of page on the worker
// before interactive form input mutates it.
func (e *Editor) ensureFormPreStash(ctx context.Context, eng *engine, doc *document, page int) {
	if e.formStashID != 0 && e.formStashPage == page {
		return
	}
	if e.formStashDirty {
		e.flushPendingFormHistory(ctx, eng, doc)
	} else if e.formStashID != 0 {
		eng.DropStashedPages(doc, []uint64{e.formStashID})
		e.formStashID = 0
	}
	if ids, err := eng.StashPages(ctx, doc, []int{page}); err == nil && len(ids) == 1 {
		e.formStashPage = page
		e.formStashID = ids[0]
		e.formStashDirty = false
	}
}

// flushPendingFormHistory commits any uncommitted interactive form edits into the
// unified worker undo/redo stack using pre-edit and post-edit stashed page snapshots.
func (e *Editor) flushPendingFormHistory(ctx context.Context, eng *engine, doc *document) {
	if !e.formStashDirty || e.formStashID == 0 || e.formStashPage < 0 {
		if e.formStashID != 0 && !e.formStashDirty {
			eng.DropStashedPages(doc, []uint64{e.formStashID})
			e.formStashID, e.formStashPage = 0, -1
		}
		return
	}
	page, preID := e.formStashPage, e.formStashID
	e.formStashID, e.formStashPage, e.formStashDirty = 0, -1, false

	// Commit active text value inside PDFium before capturing the post-edit snapshot.
	_ = eng.FormKillFocus(ctx, doc)
	postIDs, err := eng.StashPages(ctx, doc, []int{page})
	if err != nil || len(postIDs) != 1 {
		eng.DropStashedPages(doc, []uint64{preID})
		return
	}
	postID := postIDs[0]
	op := historyOp{
		stashIDs: []uint64{preID, postID},
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if _, err := eng.RestoreStashedPages(ctx, doc, []int{page}, []uint64{preID}, true); err != nil {
				return editOutcome{}, err
			}
			fields, err := eng.ListFormFields(ctx, doc, page)
			return formOutcome(page, fields), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if _, err := eng.RestoreStashedPages(ctx, doc, []int{page}, []uint64{postID}, true); err != nil {
				return editOutcome{}, err
			}
			fields, err := eng.ListFormFields(ctx, doc, page)
			return formOutcome(page, fields), err
		},
	}
	dropped := e.workerHistory.push(op)
	eng.DropStashedPages(doc, dropped)
}

func (e *Editor) dispatchFormPointer(page int, kind int, pt PagePoint, mods ui.Modifiers) {
	if e.v.document == 0 || e.v.docContext == nil {
		return
	}
	docID, docCtx, focusGen := e.v.document, e.v.docContext, e.formFocusGen
	pdfPt := toPDFiumPoint(pt)
	fwlMods := toPDFiumMods(mods)
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID || docCtx.Err() != nil {
				return
			}
			e.ensureWorkerHistory(docID)
			if kind == 1 {
				e.ensureFormPreStash(docCtx, eng, doc, page)
			}
			res, err := eng.FormPointerEvent(docCtx, doc, page, kind, pdfPt, fwlMods)
			if err != nil {
				return
			}
			if res.Changed {
				e.formStashDirty = true
				if !res.TextFocused {
					e.flushPendingFormHistory(docCtx, eng, doc)
				}
			}
			var fields []FormField
			if res.Changed {
				if raw, err := eng.ListFormFields(docCtx, doc, page); err == nil {
					fields = convertFormFields(raw)
				}
			}
			snap := e.workerHistory.snapshot()
			if e.formStashDirty {
				snap.dirty, snap.canUndo = true, true
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				if e.formFocusGen == focusGen {
					e.formTextFocused = res.TextFocused
					if res.Handled || res.TextFocused {
						e.formFocusedPage = page
					}
				}
				e.histSnap = snap
				if res.Changed {
					e.revision++
					e.v.invalidatePages([]int{page})
					if fields != nil {
						e.formFields[page] = fields
						e.formReq[page] = e.v.pageRevision(page)
					}
				} else if res.Handled {
					e.v.invalidatePages([]int{page})
				}
				return true
			})
		},
	})
}

func (e *Editor) dispatchFormKey(ev ui.KeyEvent) bool {
	if e.formFocusedPage < 0 || e.v.document == 0 || e.v.docContext == nil {
		return false
	}
	vkey := toPDFiumVKey(ev.Key)
	if vkey == 0 {
		return false
	}
	fwlMods := toPDFiumMods(ev.Mods)
	var ch rune
	if ev.Key == ui.KeySpace && ev.Mods == 0 {
		ch = ' '
	}
	e.dispatchFormInput(e.formFocusedPage, func(ctx context.Context, eng *engine, doc *document, page int) (pdfium.FormEventResult, error) {
		return eng.FormKeyEvent(ctx, doc, page, vkey, ch, fwlMods)
	})
	return true
}

func (e *Editor) dispatchFormReplaceText(text string) {
	if e.formFocusedPage < 0 || e.v.document == 0 || e.v.docContext == nil || text == "" {
		return
	}
	e.dispatchFormInput(e.formFocusedPage, func(ctx context.Context, eng *engine, doc *document, page int) (pdfium.FormEventResult, error) {
		return eng.FormReplaceText(ctx, doc, page, text)
	})
}

func (e *Editor) dispatchFormInput(page int, fn func(context.Context, *engine, *document, int) (pdfium.FormEventResult, error)) {
	docID, docCtx := e.v.document, e.v.docContext
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID || docCtx.Err() != nil {
				return
			}
			e.ensureWorkerHistory(docID)
			e.ensureFormPreStash(docCtx, eng, doc, page)
			res, err := fn(docCtx, eng, doc, page)
			if err != nil {
				return
			}
			if res.Changed {
				e.formStashDirty = true
			}
			snap := e.workerHistory.snapshot()
			if e.formStashDirty {
				snap.dirty, snap.canUndo = true, true
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				e.histSnap = snap
				if res.Changed {
					e.revision++
				}
				if res.Handled || res.Changed {
					e.v.invalidatePages([]int{page})
				}
				return true
			})
		},
	})
}

func (e *Editor) blurFormFocus() {
	if e.formFocusedPage < 0 {
		return
	}
	page := e.formFocusedPage
	e.resetFormFocusUI()
	if e.v.document == 0 || e.v.docContext == nil {
		return
	}
	docID, docCtx := e.v.document, e.v.docContext
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID {
				return
			}
			e.ensureWorkerHistory(docID)
			_ = eng.FormKillFocus(docCtx, doc)
			e.flushPendingFormHistory(docCtx, eng, doc)
			var fields []FormField
			if raw, err := eng.ListFormFields(docCtx, doc, page); err == nil {
				fields = convertFormFields(raw)
			}
			snap := e.workerHistory.snapshot()
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				e.histSnap = snap
				e.v.invalidatePages([]int{page})
				if fields != nil {
					e.formFields[page] = fields
					e.formReq[page] = e.v.pageRevision(page)
				}
				return true
			})
		},
	})
}

func convertFormFields(raw []pdfium.FormField) []FormField {
	out := make([]FormField, len(raw))
	for i, f := range raw {
		out[i] = FormField{
			Name:     f.Name,
			Label:    f.Label,
			Page:     f.Page + 1,
			Type:     FormFieldType(f.Type),
			Rect:     fromPDFiumRect(f.Rect),
			Value:    f.Value,
			Checked:  f.Checked,
			Options:  f.Options,
			Selected: f.Selected,
			ReadOnly: f.ReadOnly,
		}
	}
	return out
}

func toPDFiumMods(mods ui.Modifiers) int32 {
	var flags int32
	if mods&ui.Shift != 0 {
		flags |= 1 << 0
	}
	if mods&(ui.Ctrl|ui.Cmd) != 0 {
		flags |= 1 << 1
	}
	if mods&ui.Alt != 0 {
		flags |= 1 << 2
	}
	return flags
}

// Windows virtual-key codes expected by PDFium's FORM_OnKeyDown (fpdf_fwlevent.h).
func toPDFiumVKey(k ui.Key) int32 {
	switch k {
	case ui.KeyBackspace:
		return 0x08
	case ui.KeyTab:
		return 0x09
	case ui.KeyEnter:
		return 0x0D
	case ui.KeyEscape:
		return 0x1B
	case ui.KeySpace:
		return 0x20
	case ui.KeyEnd:
		return 0x23
	case ui.KeyHome:
		return 0x24
	case ui.KeyLeft:
		return 0x25
	case ui.KeyUp:
		return 0x26
	case ui.KeyRight:
		return 0x27
	case ui.KeyDown:
		return 0x28
	case ui.KeyDelete:
		return 0x2E
	default:
		return 0
	}
}
