package pdfium

import (
	"context"
	"fmt"
	"sync"
)

// FormFieldType matches PDFium's FPDF_FORMFIELD_* constants.
type FormFieldType int32

const (
	FormFieldUnknown     FormFieldType = 0
	FormFieldPushButton  FormFieldType = 1
	FormFieldCheckBox    FormFieldType = 2
	FormFieldRadioButton FormFieldType = 3
	FormFieldComboBox    FormFieldType = 4
	FormFieldListBox     FormFieldType = 5
	FormFieldTextField   FormFieldType = 6
	FormFieldSignature   FormFieldType = 7
)

const formFlagReadOnly = 1 << 0

// FormField describes an interactive AcroForm widget on a 0-based page.
type FormField struct {
	Name     string
	Label    string
	Page     int
	Index    int // widget annotation index on page
	Type     FormFieldType
	Rect     PageRect
	Value    string
	Checked  bool
	Options  []string
	Selected []int
	ReadOnly bool
}

// FormFieldValue specifies a value update for a form field.
type FormFieldValue struct {
	Text        *string
	Checked     *bool
	OptionIndex *int
}

// FormEventResult summarizes side effects of an interactive form event.
type FormEventResult struct {
	Handled     bool
	Changed     bool
	TextFocused bool
	Cursor      int32
}

// formFillInfo matches PDFium's FPDF_FORMFILLINFO (version 1) layout on 64-bit platforms.
type formFillInfo struct {
	version            int32
	_                  int32
	release            uintptr
	invalidate         uintptr
	outputSelectedRect uintptr
	setCursor          uintptr
	setTimer           uintptr
	killTimer          uintptr
	getLocalTime       uintptr
	onChange           uintptr
	getPage            uintptr
	getCurrentPage     uintptr
	getRotation        uintptr
	executeNamedAction uintptr
	setTextFieldFocus  uintptr
	doURIAction        uintptr
	doGoToAction       uintptr
	jsPlatform         uintptr
}

// Synchronized by mu while PDFium executes a form call on the current document.
var (
	activeFormDoc     *Document
	activeFormPage    uintptr
	activeFormPageIdx int
	activeFormChanged bool

	cbFormOnChange = sync.OnceValue(func() uintptr {
		return newFormOnChangeCallback(func(uintptr) uintptr {
			activeFormChanged = true
			return 0
		})
	})
	cbFormSetCursor = sync.OnceValue(func() uintptr {
		return newFormCursorCallback(func(_ uintptr, cursor int32) uintptr {
			if activeFormDoc != nil {
				activeFormDoc.formCursor = cursor
			}
			return 0
		})
	})
	cbFormGetPage = sync.OnceValue(func() uintptr {
		return newFormGetPageCallback(func(_ uintptr, docHandle uintptr, pageIdx int32) uintptr {
			if activeFormDoc != nil && docHandle == activeFormDoc.handle && int(pageIdx) == activeFormPageIdx {
				return activeFormPage
			}
			return 0
		})
	})
	cbFormTextFocus = sync.OnceValue(func() uintptr {
		return newFormTextFocusCallback(func(_ uintptr, _ uintptr, _ cLong, isFocus int32) uintptr {
			if activeFormDoc != nil {
				activeFormDoc.formTextFocused = isFocus != 0
			}
			return 0
		})
	})
)

func (e *Engine) ensureFormEnvLocked(doc *Document) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if doc.formHandle != 0 {
		return nil
	}
	if e.initFormFill == nil || e.exitFormFill == nil {
		return fmt.Errorf("%w: PDFium form fill unavailable", ErrUnsupported)
	}
	// Close any idle page handle loaded before the form environment existed so
	// subsequent acquirePage calls run FORM_OnAfterLoadPage consistently.
	e.flushCachedPage(doc)
	info := &formFillInfo{
		version:           1,
		setCursor:         cbFormSetCursor(),
		onChange:          cbFormOnChange(),
		getPage:           cbFormGetPage(),
		setTextFieldFocus: cbFormTextFocus(),
	}
	doc.formPin.Pin(info)
	handle := e.initFormFill(doc.handle, info)
	if handle == 0 {
		doc.formPin.Unpin()
		return fmt.Errorf("PDFium failed to initialize form fill environment")
	}
	doc.formHandle = handle
	doc.formInfo = info
	return nil
}

func (e *Engine) pageHasWidgets(page uintptr) bool {
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil || e.annotSubtype == nil {
		return false
	}
	count := int(e.getAnnotCount(page))
	for i := range count {
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		isWidget := AnnotationSubtype(e.annotSubtype(annot)) == AnnotWidget
		e.closeAnnot(annot)
		if isWidget {
			return true
		}
	}
	return false
}

// ListFormFields returns all AcroForm widget fields on a 0-based page.
func (e *Engine) ListFormFields(ctx context.Context, doc *Document, pageIndex int) ([]FormField, error) {
	if doc == nil || doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil || e.annotSubtype == nil || e.annotFormType == nil {
		return nil, fmt.Errorf("%w: PDFium form inspection unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	fields, err := e.listFormFieldsLocked(ctx, doc, pageIndex)
	if readErr := doc.finishRead(); readErr != nil {
		return nil, readErr
	}
	return fields, err
}

func (e *Engine) listFormFieldsLocked(ctx context.Context, doc *Document, pageIndex int) ([]FormField, error) {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return nil, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	if !e.pageHasWidgets(page) {
		release(ctx.Err() == nil)
		return nil, nil
	}
	// Initialize the form environment lazily only after confirming this page has widgets.
	if doc.formHandle == 0 {
		release(false)
		if err := e.ensureFormEnvLocked(doc); err != nil {
			return nil, err
		}
		page, release = e.acquirePage(doc, pageIndex)
		if page == 0 {
			return nil, fmt.Errorf("cannot load page %d", pageIndex+1)
		}
	}
	defer func() { release(ctx.Err() == nil) }()

	tr := e.pageTransform(doc, page, pageIndex)
	count := int(e.getAnnotCount(page))
	var out []FormField
	for i := range count {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		if AnnotationSubtype(e.annotSubtype(annot)) != AnnotWidget {
			e.closeAnnot(annot)
			continue
		}
		f := e.readFormField(doc.formHandle, annot, tr, pageIndex, i)
		e.closeAnnot(annot)
		out = append(out, f)
	}
	return out, nil
}

func (e *Engine) readFormField(formHandle, annot uintptr, tr PageTransform, pageIndex, annotIdx int) FormField {
	f := FormField{
		Page:  pageIndex,
		Index: annotIdx,
		Type:  FormFieldType(e.annotFormType(formHandle, annot)),
		Name:  e.readFormString(e.annotFormName, formHandle, annot),
		Label: e.readFormString(e.annotFormAltName, formHandle, annot),
		Value: e.readFormString(e.annotFormValue, formHandle, annot),
	}
	var rect pdfRect
	if e.annotGetRect != nil && e.annotGetRect(annot, &rect) != 0 {
		f.Rect = tr.PDFToRect(rect)
	}
	if e.annotFormFlags != nil {
		f.ReadOnly = e.annotFormFlags(formHandle, annot)&formFlagReadOnly != 0
	}
	if (f.Type == FormFieldCheckBox || f.Type == FormFieldRadioButton) && e.annotIsChecked != nil {
		f.Checked = e.annotIsChecked(formHandle, annot) != 0
	}
	if (f.Type == FormFieldComboBox || f.Type == FormFieldListBox) && e.annotOptionCount != nil {
		n := int(e.annotOptionCount(formHandle, annot))
		for i := range n {
			label := e.readFormOptionLabel(formHandle, annot, i)
			f.Options = append(f.Options, label)
			if e.annotOptionSelected != nil && e.annotOptionSelected(formHandle, annot, int32(i)) != 0 {
				f.Selected = append(f.Selected, i)
			}
		}
	}
	return f
}

func (e *Engine) readFormString(fn func(uintptr, uintptr, *uint16, cLong) cLong, formHandle, annot uintptr) string {
	if fn == nil {
		return ""
	}
	return readUTF16String(func(buf *uint16, n cLong) cLong {
		return fn(formHandle, annot, buf, n)
	})
}

func (e *Engine) readFormOptionLabel(formHandle, annot uintptr, index int) string {
	if e.annotOptionLabel == nil {
		return ""
	}
	return readUTF16String(func(buf *uint16, n cLong) cLong {
		return e.annotOptionLabel(formHandle, annot, int32(index), buf, n)
	})
}

// SetFormField programmatically updates an AcroForm widget identified by name on pageIndex.
func (e *Engine) SetFormField(ctx context.Context, doc *Document, pageIndex int, name string, val FormFieldValue) error {
	if doc == nil || doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanFillForms() {
		return ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil ||
		e.annotSubtype == nil || e.annotFormType == nil {
		return fmt.Errorf("%w: PDFium form editing unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.ensureFormEnvLocked(doc); err != nil {
		return err
	}
	doc.startRead(ctx)
	err := e.setFormFieldLocked(doc, pageIndex, name, val)
	if readErr := doc.finishRead(); readErr != nil && err == nil {
		err = readErr
	}
	return err
}

func (e *Engine) setFormFieldLocked(doc *Document, pageIndex int, name string, val FormFieldValue) error {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	count := int(e.getAnnotCount(page))
	for i := range count {
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		if AnnotationSubtype(e.annotSubtype(annot)) != AnnotWidget {
			e.closeAnnot(annot)
			continue
		}
		if e.readFormString(e.annotFormName, doc.formHandle, annot) != name {
			e.closeAnnot(annot)
			continue
		}
		err := e.applyFormFieldValue(doc.formHandle, page, annot, val)
		e.closeAnnot(annot)
		return err
	}
	return fmt.Errorf("%w: form field %q", ErrNotFound, name)
}

func (e *Engine) applyFormFieldValue(formHandle, page, annot uintptr, val FormFieldValue) error {
	if e.annotFormFlags != nil && e.annotFormFlags(formHandle, annot)&formFlagReadOnly != 0 {
		return ErrPermission
	}
	ft := FormFieldType(e.annotFormType(formHandle, annot))
	if e.formSetFocusedAnnot == nil {
		return fmt.Errorf("%w: FORM_SetFocusedAnnot unavailable", ErrUnsupported)
	}
	if e.formSetFocusedAnnot(formHandle, annot) == 0 {
		return fmt.Errorf("cannot focus form field")
	}
	defer func() {
		if e.formKillFocus != nil {
			e.formKillFocus(formHandle)
		}
	}()
	switch ft {
	case FormFieldTextField:
		if val.Text == nil {
			return fmt.Errorf("text field requires a Text value")
		}
		if e.formReplaceSel == nil {
			return fmt.Errorf("%w: FORM_ReplaceSelection unavailable", ErrUnsupported)
		}
		if e.formSelectAll != nil {
			e.formSelectAll(formHandle, page)
		}
		u16 := encodeUTF16(*val.Text)
		e.formReplaceSel(formHandle, page, &u16[0])
		return nil
	case FormFieldCheckBox, FormFieldRadioButton:
		if val.Checked == nil {
			return fmt.Errorf("checkbox/radio field requires a Checked value")
		}
		cur := e.annotIsChecked != nil && e.annotIsChecked(formHandle, annot) != 0
		if cur == *val.Checked {
			return nil
		}
		// Toggle by clicking the center of the widget in PDF user space.
		var r pdfRect
		if e.annotGetRect != nil && e.annotGetRect(annot, &r) != 0 && e.formLButtonDown != nil && e.formLButtonUp != nil {
			cx, cy := float64(r.left+r.right)/2, float64(r.bottom+r.top)/2
			e.formLButtonDown(formHandle, page, 0, cx, cy)
			e.formLButtonUp(formHandle, page, 0, cx, cy)
		}
		return nil
	case FormFieldComboBox, FormFieldListBox:
		if val.OptionIndex == nil {
			return fmt.Errorf("choice field requires an OptionIndex value")
		}
		if e.formSetIndexSelected == nil {
			return fmt.Errorf("%w: FORM_SetIndexSelected unavailable", ErrUnsupported)
		}
		if e.formSetIndexSelected(formHandle, page, int32(*val.OptionIndex), 1) == 0 {
			return fmt.Errorf("invalid option index %d", *val.OptionIndex)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported form field type %d", ErrUnsupported, ft)
	}
}

// FormPointerEvent dispatches mouse press/move/release in displayed page coordinates
// to PDFium's AcroForm engine.
func (e *Engine) FormPointerEvent(ctx context.Context, doc *Document, pageIndex int, kind int, pt PagePoint, mods int32) (res FormEventResult, err error) {
	if doc == nil || doc.handle == 0 || !doc.CanFillForms() {
		return FormEventResult{}, nil
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	if err := e.ensureFormEnvLocked(doc); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return FormEventResult{}, nil
	}
	defer func() { release(true) }()

	tr := e.pageTransform(doc, page, pageIndex)
	ux, uy := tr.PageToPDF(pt)
	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	var ok int32
	switch kind {
	case 0: // move
		if e.formMouseMove != nil {
			ok = e.formMouseMove(doc.formHandle, page, mods, float64(ux), float64(uy))
		}
	case 1: // press
		if e.formLButtonDown != nil {
			ok = e.formLButtonDown(doc.formHandle, page, mods, float64(ux), float64(uy))
		}
	case 2: // release
		if e.formLButtonUp != nil {
			ok = e.formLButtonUp(doc.formHandle, page, mods, float64(ux), float64(uy))
		}
	}
	return FormEventResult{
		Handled:     ok != 0,
		Changed:     activeFormChanged,
		TextFocused: doc.formTextFocused,
		Cursor:      doc.formCursor,
	}, nil
}

// FormKeyEvent dispatches a virtual key code or character rune to the focused form field.
func (e *Engine) FormKeyEvent(ctx context.Context, doc *Document, pageIndex int, vkey int32, charRune rune, mods int32) (res FormEventResult, err error) {
	if doc == nil || doc.handle == 0 || doc.formHandle == 0 {
		return FormEventResult{}, nil
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return FormEventResult{}, nil
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	var ok int32
	if vkey != 0 && e.formKeyDown != nil {
		ok = e.formKeyDown(doc.formHandle, page, vkey, mods)
	}
	if charRune != 0 && e.formChar != nil {
		if e.formChar(doc.formHandle, page, int32(charRune), mods) != 0 {
			ok = 1
		}
	}
	return FormEventResult{
		Handled:     ok != 0,
		Changed:     activeFormChanged,
		TextFocused: doc.formTextFocused,
	}, nil
}

// FormReplaceText replaces the active selection in the focused form text field (used for IME & paste).
func (e *Engine) FormReplaceText(ctx context.Context, doc *Document, pageIndex int, text string) (res FormEventResult, err error) {
	if doc == nil || doc.handle == 0 || doc.formHandle == 0 || e.formReplaceSel == nil {
		return FormEventResult{}, nil
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return FormEventResult{}, nil
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	u16 := encodeUTF16(text)
	e.formReplaceSel(doc.formHandle, page, &u16[0])
	return FormEventResult{
		Handled:     true,
		Changed:     activeFormChanged || text != "",
		TextFocused: doc.formTextFocused,
	}, nil
}

// FormKillFocus commits and blurs any focused form field.
func (e *Engine) FormKillFocus(ctx context.Context, doc *Document) (err error) {
	if doc == nil || doc.handle == 0 || doc.formHandle == 0 || e.formKillFocus == nil {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil && err == nil {
			err = readErr
		}
	}()
	e.formKillFocus(doc.formHandle)
	doc.formTextFocused = false
	doc.formCursor = 0
	return nil
}

func (e *Engine) beginFormCall(doc *Document, page uintptr, pageIndex int) {
	activeFormDoc = doc
	activeFormPage = page
	activeFormPageIdx = pageIndex
	activeFormChanged = false
	doc.formCursor = 0
}

func (e *Engine) endFormCall() {
	activeFormDoc = nil
	activeFormPage = 0
	activeFormPageIdx = -1
}
