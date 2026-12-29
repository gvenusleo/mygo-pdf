package pdfium

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"unicode/utf16"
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
	Name        string
	Label       string
	ExportValue string
	Page        int
	Index       int // widget annotation index on page
	Type        FormFieldType
	Rect        PageRect
	Value       string
	Checked     bool
	Options     []string
	Selected    []int
	ReadOnly    bool
}

// FormFieldValue specifies a value update for a form field.
type FormFieldValue struct {
	WidgetIndex     *int // optional 0-based widget annotation index (required to disambiguate radio groups)
	Text            *string
	Checked         *bool
	OptionIndex     *int
	SelectedIndices []int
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
			if activeFormDoc != nil && docHandle == activeFormDoc.handle {
				if int(pageIdx) == activeFormPageIdx && activeFormPage != 0 {
					return activeFormPage
				}
				if activeFormDoc.formPage != 0 && int(pageIdx) == activeFormDoc.formPageIndex {
					return activeFormDoc.formPage
				}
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

func (e *Engine) pageHasWidgetsCached(doc *Document, page uintptr, pageIndex int) bool {
	if doc != nil && doc.widgetPages != nil {
		if has, ok := doc.widgetPages[pageIndex]; ok {
			return has
		}
	}
	has := e.pageHasWidgets(page)
	if doc != nil {
		if doc.widgetPages == nil {
			doc.widgetPages = make(map[int]bool)
		}
		doc.widgetPages[pageIndex] = has
	}
	return has
}

// ListFormFields returns all AcroForm widget fields on a 0-based page.
func (e *Engine) ListFormFields(ctx context.Context, doc *Document, pageIndex int) (fields []FormField, err error) {
	if doc == nil {
		return nil, ErrInvalidPDF
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil || e.annotSubtype == nil || e.annotFormType == nil {
		return nil, fmt.Errorf("%w: PDFium form inspection unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return nil, ErrInvalidPDF
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			fields, err = nil, readErr
		}
	}()
	return e.listFormFieldsLocked(ctx, doc, pageIndex)
}

func (e *Engine) listFormFieldsLocked(ctx context.Context, doc *Document, pageIndex int) ([]FormField, error) {
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return nil, fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	if !e.pageHasWidgetsCached(doc, page, pageIndex) {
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
		Page:        pageIndex,
		Index:       annotIdx,
		Type:        FormFieldType(e.annotFormType(formHandle, annot)),
		Name:        e.readFormString(e.annotFormName, formHandle, annot),
		Label:       e.readFormString(e.annotFormAltName, formHandle, annot),
		Value:       e.readFormString(e.annotFormValue, formHandle, annot),
		ExportValue: e.readFormString(e.annotFormExportVal, formHandle, annot),
	}
	var rect pdfRect
	if e.annotGetRect != nil && e.annotGetRect(annot, &rect) != 0 {
		f.Rect = tr.PDFToRect(rect)
	}
	if e.annotFormFlags != nil {
		flags := e.annotFormFlags(formHandle, annot)
		f.ReadOnly = flags >= 0 && flags&formFlagReadOnly != 0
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

// SetFormField programmatically updates an AcroForm widget identified by name
// (and optional WidgetIndex) on pageIndex.
func (e *Engine) SetFormField(ctx context.Context, doc *Document, pageIndex int, name string, val FormFieldValue) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil ||
		e.annotSubtype == nil || e.annotFormType == nil {
		return fmt.Errorf("%w: PDFium form editing unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanFillForms() {
		return ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = e.ensureFormEnvLocked(doc); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			err = readErr
		}
	}()
	return e.setFormFieldLocked(doc, pageIndex, name, val)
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
	if val.WidgetIndex != nil {
		idx := *val.WidgetIndex
		if idx < 0 || idx >= count {
			return fmt.Errorf("%w: widget %d", ErrNotFound, idx)
		}
		annot := e.getAnnot(page, int32(idx))
		if annot == 0 {
			return fmt.Errorf("%w: widget %d", ErrNotFound, idx)
		}
		defer e.closeAnnot(annot)
		if AnnotationSubtype(e.annotSubtype(annot)) != AnnotWidget {
			return fmt.Errorf("%w: annotation %d is not a form widget", ErrNotFound, idx)
		}
		if name != "" && e.readFormString(e.annotFormName, doc.formHandle, annot) != name {
			return fmt.Errorf("%w: form field %q at widget %d", ErrNotFound, name, idx)
		}
		return e.applyFormFieldValue(doc.formHandle, page, annot, val)
	}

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

// RestoreFormFields restores interactive AcroForm field values on pageIndex
// from a previously captured ListFormFields snapshot in place. Updating live
// widgets preserves /AcroForm /Fields integrity across Undo/Redo and Save.
func (e *Engine) RestoreFormFields(ctx context.Context, doc *Document, pageIndex int, snapshot []FormField) (err error) {
	if doc == nil {
		return ErrInvalidPDF
	}
	if e.getAnnotCount == nil || e.getAnnot == nil || e.closeAnnot == nil ||
		e.annotSubtype == nil || e.annotFormType == nil {
		return fmt.Errorf("%w: PDFium form editing unavailable", ErrUnsupported)
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return ErrInvalidPDF
	}
	if !doc.CanFillForms() {
		return ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = e.ensureFormEnvLocked(doc); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			err = readErr
		}
	}()
	return e.restoreFormFieldsLocked(ctx, doc, pageIndex, snapshot)
}

func (e *Engine) restoreFormFieldsLocked(ctx context.Context, doc *Document, pageIndex int, snapshot []FormField) error {
	if len(snapshot) == 0 {
		return nil
	}
	if doc.formHandle != 0 && e.formKillFocus != nil && (doc.formTextFocused || doc.formPage != 0) {
		fp, fpIdx := doc.cachedPage, doc.cachedPageIndex
		if doc.formPage != 0 {
			fp, fpIdx = doc.formPage, doc.formPageIndex
		}
		e.beginFormCall(doc, fp, fpIdx)
		e.formKillFocus(doc.formHandle)
		e.endFormCall()
		doc.formTextFocused = false
		doc.formCursor = 0
		if doc.formPage != 0 && !doc.formPageInUse && doc.formPageIndex != pageIndex {
			e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
			doc.formPage = 0
		}
	}
	page, release := e.acquirePage(doc, pageIndex)
	if page == 0 {
		return fmt.Errorf("cannot load page %d", pageIndex+1)
	}
	defer func() { release(ctx.Err() == nil) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	tr := e.pageTransform(doc, page, pageIndex)
	count := int(e.getAnnotCount(page))
	for _, want := range snapshot {
		if err := ctx.Err(); err != nil {
			return err
		}
		if want.ReadOnly {
			continue
		}
		annot := e.findWidgetForSnapshot(doc.formHandle, page, count, want)
		if annot == 0 {
			continue
		}
		cur := e.readFormField(doc.formHandle, annot, tr, pageIndex, want.Index)
		val, needApply := formRestoreValue(cur, want)
		var applyErr error
		if needApply {
			applyErr = e.applyFormFieldValue(doc.formHandle, page, annot, val)
		}
		e.closeAnnot(annot)
		if applyErr != nil {
			return applyErr
		}
	}
	return nil
}

func (e *Engine) findWidgetForSnapshot(formHandle, page uintptr, count int, want FormField) uintptr {
	if want.Index >= 0 && want.Index < count {
		if annot := e.getAnnot(page, int32(want.Index)); annot != 0 {
			if AnnotationSubtype(e.annotSubtype(annot)) == AnnotWidget &&
				(want.Name == "" || e.readFormString(e.annotFormName, formHandle, annot) == want.Name) {
				return annot
			}
			e.closeAnnot(annot)
		}
	}
	if want.Name == "" {
		return 0
	}
	for i := range count {
		annot := e.getAnnot(page, int32(i))
		if annot == 0 {
			continue
		}
		if AnnotationSubtype(e.annotSubtype(annot)) == AnnotWidget &&
			e.readFormString(e.annotFormName, formHandle, annot) == want.Name {
			return annot
		}
		e.closeAnnot(annot)
	}
	return 0
}

func formRestoreValue(cur, want FormField) (FormFieldValue, bool) {
	switch want.Type {
	case FormFieldTextField:
		if cur.Value == want.Value {
			return FormFieldValue{}, false
		}
		return FormFieldValue{Text: new(want.Value)}, true
	case FormFieldCheckBox:
		if cur.Checked == want.Checked {
			return FormFieldValue{}, false
		}
		return FormFieldValue{Checked: new(want.Checked)}, true
	case FormFieldRadioButton:
		if !want.Checked || cur.Checked == want.Checked {
			return FormFieldValue{}, false
		}
		return FormFieldValue{Checked: new(true)}, true
	case FormFieldComboBox:
		if cur.Value == want.Value && slices.Equal(cur.Selected, want.Selected) {
			return FormFieldValue{}, false
		}
		if len(want.Selected) > 0 {
			idx := want.Selected[0]
			if idx >= 0 && idx < len(want.Options) && want.Options[idx] == want.Value {
				return FormFieldValue{OptionIndex: new(idx)}, true
			}
		}
		if len(want.Selected) == 0 && want.Value == "" && len(cur.Selected) > 0 {
			return FormFieldValue{SelectedIndices: []int{}}, true
		}
		return FormFieldValue{Text: new(want.Value)}, true
	case FormFieldListBox:
		if slices.Equal(cur.Selected, want.Selected) {
			return FormFieldValue{}, false
		}
		sel := slices.Clone(want.Selected)
		if sel == nil {
			sel = []int{}
		}
		return FormFieldValue{SelectedIndices: sel}, true
	default:
		return FormFieldValue{}, false
	}
}

func (e *Engine) applyFormFieldValue(formHandle, page, annot uintptr, val FormFieldValue) error {
	if e.annotFormFlags != nil {
		flags := e.annotFormFlags(formHandle, annot)
		if flags >= 0 && flags&formFlagReadOnly != 0 {
			return ErrPermission
		}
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
		return e.replaceFormFieldText(formHandle, page, *val.Text)
	case FormFieldCheckBox, FormFieldRadioButton:
		if val.Checked == nil {
			return fmt.Errorf("checkbox/radio field requires a Checked value")
		}
		cur := e.annotIsChecked != nil && e.annotIsChecked(formHandle, annot) != 0
		if cur == *val.Checked {
			return nil
		}
		if ft == FormFieldRadioButton && !*val.Checked {
			return fmt.Errorf("%w: radio buttons cannot be unchecked directly; select another option in the group", ErrUnsupported)
		}
		if e.annotGetRect == nil || e.formLButtonDown == nil || e.formLButtonUp == nil {
			return fmt.Errorf("%w: PDFium form click unavailable", ErrUnsupported)
		}
		var r pdfRect
		if e.annotGetRect(annot, &r) == 0 {
			return fmt.Errorf("cannot read form widget bounds")
		}
		cx, cy := float64(r.left+r.right)/2, float64(r.bottom+r.top)/2
		e.formLButtonDown(formHandle, page, 0, cx, cy)
		e.formLButtonUp(formHandle, page, 0, cx, cy)
		return nil
	case FormFieldComboBox, FormFieldListBox:
		if ft == FormFieldComboBox && val.Text != nil {
			return e.replaceFormFieldText(formHandle, page, *val.Text)
		}
		if e.formSetIndexSelected == nil {
			return fmt.Errorf("%w: FORM_SetIndexSelected unavailable", ErrUnsupported)
		}
		if val.SelectedIndices != nil {
			count := 0
			if e.annotOptionCount != nil {
				count = int(e.annotOptionCount(formHandle, annot))
			}
			for _, idx := range val.SelectedIndices {
				if idx < 0 || idx >= count {
					return fmt.Errorf("invalid option index %d", idx)
				}
			}
			for i := range count {
				want := int32(0)
				if slices.Contains(val.SelectedIndices, i) {
					want = 1
				}
				e.formSetIndexSelected(formHandle, page, int32(i), want)
			}
			return nil
		}
		if val.OptionIndex == nil {
			return fmt.Errorf("choice field requires OptionIndex, SelectedIndices, or Text")
		}
		if e.formSetIndexSelected(formHandle, page, int32(*val.OptionIndex), 1) == 0 {
			return fmt.Errorf("invalid option index %d", *val.OptionIndex)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported form field type %d", ErrUnsupported, ft)
	}
}

func (e *Engine) replaceFormFieldText(formHandle, page uintptr, text string) error {
	if e.formReplaceSel == nil {
		return fmt.Errorf("%w: FORM_ReplaceSelection unavailable", ErrUnsupported)
	}
	if e.formSelectAll != nil {
		e.formSelectAll(formHandle, page)
	}
	u16 := encodeUTF16(text)
	e.formReplaceSel(formHandle, page, &u16[0])
	return nil
}

// FormPointerEvent dispatches mouse press/move/release in displayed page coordinates
// to PDFium's AcroForm engine.
func (e *Engine) FormPointerEvent(ctx context.Context, doc *Document, pageIndex int, kind int, pt PagePoint, mods int32) (res FormEventResult, err error) {
	if doc == nil {
		return FormEventResult{}, ErrInvalidPDF
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 {
		return FormEventResult{}, ErrInvalidPDF
	}
	if !doc.CanFillForms() {
		return FormEventResult{}, ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, fmt.Errorf("%w: %d", ErrInvalidPage, pageIndex+1)
	}
	if err = ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	if err = e.ensureFormEnvLocked(doc); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquireFormPage(doc, pageIndex)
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
	if doc == nil {
		return FormEventResult{}, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 || doc.formHandle == 0 {
		return FormEventResult{}, nil
	}
	if !doc.CanFillForms() {
		return FormEventResult{}, ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, nil
	}
	if err = ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquireFormPage(doc, pageIndex)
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
		if charRune > 0xFFFF {
			r1, r2 := utf16.EncodeRune(charRune)
			if e.formChar(doc.formHandle, page, int32(r1), mods) != 0 {
				ok = 1
			}
			if e.formChar(doc.formHandle, page, int32(r2), mods) != 0 {
				ok = 1
			}
		} else if e.formChar(doc.formHandle, page, int32(charRune), mods) != 0 {
			ok = 1
		}
	}
	const (
		vkBackspace = 0x08
		vkDelete    = 0x2E
	)
	// PDFium does not always emit FFI_OnChange immediately for text-editing
	// keystrokes inside a focused edit control until focus leaves the widget.
	mutatingKey := charRune != 0 || vkey == vkBackspace || vkey == vkDelete
	return FormEventResult{
		Handled:     ok != 0,
		Changed:     activeFormChanged || (ok != 0 && doc.formTextFocused && mutatingKey),
		TextFocused: doc.formTextFocused,
	}, nil
}

// FormReplaceText replaces the active selection in the focused form text field (used for IME & paste).
func (e *Engine) FormReplaceText(ctx context.Context, doc *Document, pageIndex int, text string) (res FormEventResult, err error) {
	if doc == nil || e.formReplaceSel == nil {
		return FormEventResult{}, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 || doc.formHandle == 0 || !doc.formTextFocused {
		return FormEventResult{}, nil
	}
	if !doc.CanFillForms() {
		return FormEventResult{}, ErrPermission
	}
	if pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, nil
	}
	if err = ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquireFormPage(doc, pageIndex)
	if page == 0 {
		return FormEventResult{}, nil
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()

	u16 := encodeUTF16(text)
	e.formReplaceSel(doc.formHandle, page, &u16[0])
	// PDFium's FORM_ReplaceSelection does not always fire FFI_OnChange immediately,
	// so report Changed whenever non-empty text was inserted into a focused text field.
	return FormEventResult{
		Handled:     true,
		Changed:     activeFormChanged || text != "",
		TextFocused: doc.formTextFocused,
	}, nil
}

// FormSelectAll selects all text in the currently focused form field.
func (e *Engine) FormSelectAll(ctx context.Context, doc *Document, pageIndex int) (res FormEventResult, err error) {
	if doc == nil || e.formSelectAll == nil {
		return FormEventResult{}, nil
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 || doc.formHandle == 0 || !doc.formTextFocused || pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return FormEventResult{}, nil
	}
	if err = ctx.Err(); err != nil {
		return FormEventResult{}, err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			res, err = FormEventResult{}, readErr
		}
	}()
	page, release := e.acquireFormPage(doc, pageIndex)
	if page == 0 {
		return FormEventResult{}, nil
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()
	ok := e.formSelectAll(doc.formHandle, page)
	return FormEventResult{Handled: ok != 0, TextFocused: doc.formTextFocused}, nil
}

// FormSelectedText returns the currently selected text inside the focused form field.
func (e *Engine) FormSelectedText(ctx context.Context, doc *Document, pageIndex int) (text string, err error) {
	if doc == nil || e.formGetSelectedText == nil {
		return "", nil
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 || doc.formHandle == 0 || !doc.formTextFocused || pageIndex < 0 || pageIndex >= len(doc.Pages) {
		return "", nil
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			text, err = "", readErr
		}
	}()
	page, release := e.acquireFormPage(doc, pageIndex)
	if page == 0 {
		return "", nil
	}
	defer func() { release(true) }()

	e.beginFormCall(doc, page, pageIndex)
	defer e.endFormCall()
	return readUTF16String(func(buf *uint16, n cLong) cLong {
		return e.formGetSelectedText(doc.formHandle, page, buf, n)
	}), nil
}

// FormKillFocus commits and blurs any focused form field.
func (e *Engine) FormKillFocus(ctx context.Context, doc *Document) (err error) {
	if doc == nil || e.formKillFocus == nil {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if doc.handle == 0 || doc.formHandle == 0 {
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	doc.startRead(ctx)
	defer func() {
		if readErr := doc.finishRead(); readErr != nil {
			err = readErr
		}
	}()
	page, pageIdx := doc.cachedPage, doc.cachedPageIndex
	if doc.formPage != 0 {
		page, pageIdx = doc.formPage, doc.formPageIndex
	}
	e.beginFormCall(doc, page, pageIdx)
	e.formKillFocus(doc.formHandle)
	e.endFormCall()
	doc.formTextFocused = false
	doc.formCursor = 0
	if doc.formPage != 0 && !doc.formPageInUse {
		e.closeFormPage(doc, doc.formPage, doc.formPageIndex)
		doc.formPage = 0
	}
	return nil
}

func (e *Engine) beginFormCall(doc *Document, page uintptr, pageIndex int) {
	activeFormDoc = doc
	activeFormPage = page
	activeFormPageIdx = pageIndex
	activeFormChanged = false
}

func (e *Engine) endFormCall() {
	activeFormDoc = nil
	activeFormPage = 0
	activeFormPageIdx = -1
}
