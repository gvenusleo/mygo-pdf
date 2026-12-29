package pdf

import (
	"context"
	"slices"
	"sync"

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

// FormField describes an AcroForm widget on a 1-based page.
// Index is the widget's 0-based annotation index on the page, which can be
// passed in [FormValue.WidgetIndex] to disambiguate radio button groups that
// share one Name.
type FormField struct {
	Name        string
	Label       string
	ExportValue string
	Page        int
	Index       int
	Type        FormFieldType
	Rect        PageRect
	Value       string
	Checked     bool
	Options     []string
	Selected    []int
	ReadOnly    bool
}

// FormValue holds an update for an AcroForm field. Set Text for text fields or
// editable combo boxes, Checked for checkboxes/radio buttons, OptionIndex for
// single-select choice fields, or SelectedIndices for multi-select list boxes.
// Set WidgetIndex when targeting a specific radio button widget in a group.
type FormValue struct {
	WidgetIndex     *int
	Text            *string
	Checked         *bool
	OptionIndex     *int
	SelectedIndices []int
}

func cloneFormValue(v FormValue) pdfium.FormFieldValue {
	out := pdfium.FormFieldValue{
		SelectedIndices: slices.Clone(v.SelectedIndices),
	}
	if v.WidgetIndex != nil {
		out.WidgetIndex = new(*v.WidgetIndex)
	}
	if v.Text != nil {
		out.Text = new(*v.Text)
	}
	if v.Checked != nil {
		out.Checked = new(*v.Checked)
	}
	if v.OptionIndex != nil {
		out.OptionIndex = new(*v.OptionIndex)
	}
	return out
}

// ReadFormFields reads all interactive AcroForm fields on a 1-based page and
// delivers them to onResult on the window's UI thread. Once a non-zero request
// ID is returned, onResult is guaranteed to be called (with an error on
// cancellation, document switch, or viewer closure).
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
	var doneOnce sync.Once
	finish := func(list []FormField, err error) {
		doneOnce.Do(func() {
			cleanup()
			e.v.publish(func() {
				if err == nil && e.v.document == docID && !e.v.closed && e.v.pageRevision(idx) == rev {
					e.formFields[idx] = slices.Clone(list)
					e.formReq[idx] = rev
				}
				onResult(list, err)
			})
		})
	}
	e.v.worker.submitEdit(&editJob{
		ctx:      linked,
		document: docID,
		onCancel: func() {
			if err := orig.Err(); err != nil {
				finish(nil, err)
			} else {
				finish(nil, ErrNotEditable)
			}
		},
		run: func(eng *engine, doc *document) {
			if err := linked.Err(); err != nil {
				if origErr := orig.Err(); origErr != nil {
					finish(nil, origErr)
				} else {
					finish(nil, ErrNotEditable)
				}
				return
			}
			if doc == nil || doc.ID != docID {
				finish(nil, ErrNotEditable)
				return
			}
			raw, err := eng.ListFormFields(linked, doc, idx)
			var list []FormField
			if err == nil {
				list = convertFormFields(raw)
			}
			finish(list, err)
		},
	})
	return reqID
}

// SetFormField updates an AcroForm field on a 1-based page with lossless undo support.
func (e *Editor) SetFormField(ctx context.Context, page int, name string, value FormValue) error {
	if err := e.beginMutation(ctx); err != nil {
		return err
	}
	if err := e.requireFillForms(); err != nil {
		return err
	}
	idx, err := e.checkPage(page)
	if err != nil {
		return err
	}
	if name == "" && value.WidgetIndex == nil {
		return ErrNotFound
	}
	pdfVal := cloneFormValue(value)
	e.submitMutation(ctx, e.v.document, func(ctx context.Context, eng *engine, doc *document) (editOutcome, historyOp, error) {
		return runSetFormField(ctx, eng, doc, idx, name, pdfVal)
	})
	return nil
}

func runSetFormField(ctx context.Context, eng *engine, doc *document, idx int, name string, val pdfium.FormFieldValue) (editOutcome, historyOp, error) {
	before, err := eng.ListFormFields(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	if err := eng.SetFormField(ctx, doc, idx, name, val); err != nil {
		return editOutcome{}, historyOp{}, err
	}
	after, err := eng.ListFormFields(ctx, doc, idx)
	if err != nil {
		return editOutcome{}, historyOp{}, err
	}
	if formFieldsEqual(before, after) {
		return editOutcome{noOp: true}, historyOp{}, nil
	}
	op := historyOp{
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.RestoreFormFields(ctx, doc, idx, before); err != nil {
				return editOutcome{}, err
			}
			restored, err := eng.ListFormFields(ctx, doc, idx)
			return formOutcome(idx, restored), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.RestoreFormFields(ctx, doc, idx, after); err != nil {
				return editOutcome{}, err
			}
			reapplied, err := eng.ListFormFields(ctx, doc, idx)
			return formOutcome(idx, reapplied), err
		},
	}
	return formOutcome(idx, after), op, nil
}

func formFieldsEqual(a, b []pdfium.FormField) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Index != b[i].Index || a[i].Name != b[i].Name || a[i].Type != b[i].Type ||
			a[i].Value != b[i].Value || a[i].Checked != b[i].Checked ||
			!slices.Equal(a[i].Selected, b[i].Selected) {
			return false
		}
	}
	return true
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
		if rectContains(f.Rect, pt) {
			return f, true
		}
	}
	return FormField{}, false
}

// ensureFormPreSnapshot captures a pre-edit snapshot of the page's AcroForm
// values on the worker before interactive form input mutates them.
func (e *Editor) ensureFormPreSnapshot(ctx context.Context, eng *engine, doc *document, page int) {
	if e.formPrePage == page && len(e.formPreFields) > 0 {
		return
	}
	if e.formPreDirty {
		e.flushPendingFormHistory(ctx, eng, doc)
	} else {
		e.formPreFields = nil
		e.formPrePage = -1
	}
	if fields, err := eng.ListFormFields(ctx, doc, page); err == nil && len(fields) > 0 {
		e.formPrePage = page
		e.formPreFields = fields
		e.formPreDirty = false
	}
}

// flushPendingFormHistory commits any uncommitted interactive form edits into
// the unified worker undo/redo stack using pre-edit and post-edit field snapshots.
func (e *Editor) flushPendingFormHistory(ctx context.Context, eng *engine, doc *document) {
	if !e.formPreDirty || len(e.formPreFields) == 0 || e.formPrePage < 0 {
		if !e.formPreDirty {
			e.formPreFields = nil
			e.formPrePage = -1
		}
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	page, preFields := e.formPrePage, e.formPreFields

	// Commit active text value inside PDFium before capturing the post-edit snapshot.
	_ = eng.FormKillFocus(ctx, doc)
	postFields, err := eng.ListFormFields(ctx, doc, page)
	if err != nil {
		// Preserve preFields and dirty flag on context cancellation so a transient
		// caller timeout never drops Dirty/CanUndo state.
		if ctx.Err() != nil {
			return
		}
		e.formPreFields, e.formPrePage, e.formPreDirty = nil, -1, false
		return
	}
	e.formPreFields, e.formPrePage, e.formPreDirty = nil, -1, false
	if formFieldsEqual(preFields, postFields) {
		return
	}
	op := historyOp{
		undo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.RestoreFormFields(ctx, doc, page, preFields); err != nil {
				return editOutcome{}, err
			}
			fields, err := eng.ListFormFields(ctx, doc, page)
			return formOutcome(page, fields), err
		},
		redo: func(ctx context.Context, eng *engine, doc *document) (editOutcome, error) {
			if err := eng.RestoreFormFields(ctx, doc, page, postFields); err != nil {
				return editOutcome{}, err
			}
			fields, err := eng.ListFormFields(ctx, doc, page)
			return formOutcome(page, fields), err
		},
	}
	dropped := e.workerHistory.push(op)
	eng.DropStashedPages(doc, dropped)
}

func (e *Editor) dispatchFormPointer(page, prevFormPage int, kind int, pt PagePoint, mods ui.Modifiers) {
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
			var prevFields []FormField
			switchedPage := kind == 1 && prevFormPage >= 0 && prevFormPage != page
			if kind == 1 && doc.CanFillForms() {
				e.ensureFormPreSnapshot(docCtx, eng, doc, page)
			}
			if switchedPage {
				if raw, fErr := eng.ListFormFields(docCtx, doc, prevFormPage); fErr == nil {
					prevFields = convertFormFields(raw)
				}
			}
			res, err := eng.FormPointerEvent(docCtx, doc, page, kind, pdfPt, fwlMods)
			if err != nil {
				e.v.deliver(docCtx, func() bool {
					if e.v.document != docID {
						return false
					}
					e.err = err
					e.resetFormFocusUI()
					e.v.notify()
					return true
				})
				return
			}
			if res.Changed {
				e.formPreDirty = true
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
			if e.formPreDirty {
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
				if switchedPage {
					e.v.invalidatePages([]int{prevFormPage})
					prevRev := e.v.pageRevision(prevFormPage)
					if prevFields != nil {
						e.formFields[prevFormPage] = prevFields
						e.formReq[prevFormPage] = prevRev
					}
					if _, hadAnnot := e.annotReq[prevFormPage]; hadAnnot {
						e.annotReq[prevFormPage] = prevRev
					}
				}
				if res.Changed {
					e.revision++
					e.v.invalidatePages([]int{page})
					rev := e.v.pageRevision(page)
					if fields != nil {
						e.formFields[page] = fields
						e.formReq[page] = rev
					}
					if _, hadAnnot := e.annotReq[page]; hadAnnot {
						e.annotReq[page] = rev
					}
				} else if res.Handled {
					e.v.invalidatePages([]int{page})
					rev := e.v.pageRevision(page)
					if _, hadAnnot := e.annotReq[page]; hadAnnot {
						e.annotReq[page] = rev
					}
					if _, hadForm := e.formReq[page]; hadForm {
						e.formReq[page] = rev
					}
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
	switch {
	case ev.Key == ui.KeySpace && ev.Mods&^ui.Shift == 0:
		ch = ' '
	case ev.Key == ui.KeyEnter && ev.Mods == 0:
		ch = '\r'
	case ev.Key == ui.KeyBackspace && ev.Mods&^ui.Shift == 0:
		ch = '\b'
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

func (e *Editor) dispatchFormSelectAll() bool {
	if e.formFocusedPage < 0 || !e.formTextFocused || e.v.document == 0 || e.v.docContext == nil {
		return false
	}
	e.dispatchFormInput(e.formFocusedPage, func(ctx context.Context, eng *engine, doc *document, page int) (pdfium.FormEventResult, error) {
		return eng.FormSelectAll(ctx, doc, page)
	})
	return true
}

func (e *Editor) dispatchFormCopy(c *ui.Context, cut bool) bool {
	if e.formFocusedPage < 0 || !e.formTextFocused || e.v.document == 0 || e.v.docContext == nil {
		return false
	}
	page, docID, docCtx := e.formFocusedPage, e.v.document, e.v.docContext
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID || docCtx.Err() != nil {
				return
			}
			e.ensureWorkerHistory(docID)
			text, err := eng.FormSelectedText(docCtx, doc, page)
			if err != nil || text == "" {
				return
			}
			var changed bool
			if cut && doc.CanFillForms() {
				e.ensureFormPreSnapshot(docCtx, eng, doc, page)
				if res, rErr := eng.FormReplaceText(docCtx, doc, page, ""); rErr == nil && res.Handled {
					e.formPreDirty = true
					changed = true
				}
			}
			snap := e.workerHistory.snapshot()
			if e.formPreDirty {
				snap.dirty, snap.canUndo = true, true
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				if c != nil {
					c.WriteClipboard(text)
				}
				if changed {
					e.histSnap = snap
					e.revision++
					e.v.invalidatePages([]int{page})
					rev := e.v.pageRevision(page)
					if _, ok := e.annotReq[page]; ok {
						e.annotReq[page] = rev
					}
					if _, ok := e.formReq[page]; ok {
						e.formReq[page] = rev
					}
				}
				return true
			})
		},
	})
	return true
}

func (e *Editor) dispatchFormPaste(c *ui.Context) bool {
	if e.formFocusedPage < 0 || !e.formTextFocused || c == nil {
		return false
	}
	text := c.Clipboard().Text()
	if text == "" {
		return true
	}
	e.dispatchFormReplaceText(text)
	return true
}

func (e *Editor) dispatchFormInput(page int, fn func(context.Context, *engine, *document, int) (pdfium.FormEventResult, error)) {
	docID, docCtx, focusGen := e.v.document, e.v.docContext, e.formFocusGen
	e.v.worker.submitEdit(&editJob{
		ctx:      docCtx,
		document: docID,
		run: func(eng *engine, doc *document) {
			if doc == nil || doc.ID != docID || docCtx.Err() != nil {
				return
			}
			e.ensureWorkerHistory(docID)
			if doc.CanFillForms() {
				e.ensureFormPreSnapshot(docCtx, eng, doc, page)
			}
			res, err := fn(docCtx, eng, doc, page)
			if err != nil {
				return
			}
			if res.Changed {
				e.formPreDirty = true
			}
			snap := e.workerHistory.snapshot()
			if e.formPreDirty {
				snap.dirty, snap.canUndo = true, true
			}
			e.v.deliver(docCtx, func() bool {
				if e.v.document != docID {
					return false
				}
				if e.formFocusGen == focusGen {
					e.formTextFocused = res.TextFocused
				}
				e.histSnap = snap
				if res.Changed {
					e.revision++
				}
				if res.Handled || res.Changed {
					e.v.invalidatePages([]int{page})
					rev := e.v.pageRevision(page)
					// Avoid re-running ListAnnotations and ListFormFields on every form keystroke.
					if _, hadAnnot := e.annotReq[page]; hadAnnot {
						e.annotReq[page] = rev
					}
					if _, hadForm := e.formReq[page]; hadForm {
						e.formReq[page] = rev
					}
				} else {
					e.v.notify()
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
				rev := e.v.pageRevision(page)
				if fields != nil {
					e.formFields[page] = fields
					e.formReq[page] = rev
				}
				if _, hadAnnot := e.annotReq[page]; hadAnnot {
					e.annotReq[page] = rev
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
			Name:        f.Name,
			Label:       f.Label,
			ExportValue: f.ExportValue,
			Page:        f.Page + 1,
			Index:       f.Index,
			Type:        FormFieldType(f.Type),
			Rect:        fromPDFiumRect(f.Rect),
			Value:       f.Value,
			Checked:     f.Checked,
			Options:     f.Options,
			Selected:    f.Selected,
			ReadOnly:    f.ReadOnly,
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
