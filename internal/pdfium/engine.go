package pdfium

import (
	"fmt"
	"path/filepath"
	"runtime"
	"unsafe"

	"errors"
	"sync"

	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// The ABI follows the public headers for PDFium chromium/8218.
// An unsigned long is 64 bits on Unix LP64 and 32 bits on Windows LLP64.
type Engine struct {
	initLibrary     func()
	loadDocument    func(*byte, uintptr, *byte) (uintptr, cLong)
	loadCustom      func(*fileAccess, *byte) (uintptr, cLong)
	closeDocument   func(uintptr)
	pageCount       func(uintptr) int32
	userPermissions func(uintptr) cLong
	pageSize        func(uintptr, int32, *render.PageSize) int32
	loadPage        func(uintptr, int32) uintptr
	closePage       func(uintptr)
	createBitmap    func(int32, int32, int32, unsafe.Pointer, int32) uintptr
	fillBitmap      func(uintptr, int32, int32, int32, int32, cLong) int32
	destroyBitmap   func(uintptr)
	renderBitmap    func(uintptr, uintptr, int32, int32, int32, int32, int32, int32)
	renderStart     func(uintptr, uintptr, int32, int32, int32, int32, int32, int32, *renderPause) int32
	renderContinue  func(uintptr, *renderPause) int32
	renderClose     func(uintptr)
	pageToDevice    func(uintptr, int32, int32, int32, int32, int32, float64, float64, *int32, *int32) int32
	loadText        func(uintptr) uintptr
	closeText       func(uintptr)
	charCount       func(uintptr) int32
	charBox         func(uintptr, int32, *float64, *float64, *float64, *float64) int32
	looseCharBox    func(uintptr, int32, *pdfRect) int32
	charAngle       func(uintptr, int32) float32
	pageRotation    func(uintptr) int32
	getText         func(uintptr, int32, int32, *uint16) int32
	nextLink        func(uintptr, *int32, *uintptr) int32
	linkRect        func(uintptr, *pdfRect) int32
	linkDest        func(uintptr, uintptr) uintptr
	linkAction      func(uintptr) uintptr
	actionType      func(uintptr) cLong
	actionDest      func(uintptr, uintptr) uintptr
	actionURI       func(uintptr, uintptr, *byte, cLong) cLong
	destPage        func(uintptr, uintptr) int32
	destView        func(uintptr, *cLong, *float32) cLong
	destLocation    func(uintptr, *int32, *int32, *int32, *float32, *float32, *float32) int32
	pageBounds      func(uintptr, *pdfRect) int32
	pageObjectCount func(uintptr) int32
	pageObject      func(uintptr, int32) uintptr
	objectBounds    func(uintptr, *float32, *float32, *float32, *float32) int32
	objectActive    func(uintptr, *int32) int32
	loadWebLinks    func(uintptr) uintptr
	closeWebLinks   func(uintptr)
	webLinkCount    func(uintptr) int32
	webLinkURL      func(uintptr, int32, *uint16, int32) int32
	webRectCount    func(uintptr, int32) int32
	webRect         func(uintptr, int32, int32, *float64, *float64, *float64, *float64) int32
	bookmarkFirst   func(uintptr, uintptr) uintptr
	bookmarkNext    func(uintptr, uintptr) uintptr
	bookmarkTitle   func(uintptr, *uint16, cLong) cLong
	bookmarkDest    func(uintptr, uintptr) uintptr
	bookmarkAction  func(uintptr) uintptr
	findStart       func(uintptr, *uint16, cLong, int32) uintptr
	findNext        func(uintptr) int32
	findPrev        func(uintptr) int32
	findIndex       func(uintptr) int32
	findCount       func(uintptr) int32
	findClose       func(uintptr)
	countTextRects  func(uintptr, int32, int32) int32
	getTextRect     func(uintptr, int32, *float64, *float64, *float64, *float64) int32

	// Editing, saving, and annotation symbols (loaded optionally so read-only overrides stay valid).
	createDocument     func() uintptr
	saveAsCopy         func(uintptr, *fileWrite, cLong) int32
	saveWithVersion    func(uintptr, *fileWrite, cLong, int32) int32
	importPagesByIndex func(uintptr, uintptr, *int32, cLong, int32) int32
	deletePage         func(uintptr, int32)
	getMediaBox        func(uintptr, *float32, *float32, *float32, *float32) int32
	getCropBox         func(uintptr, *float32, *float32, *float32, *float32) int32
	createAnnot        func(uintptr, int32) uintptr
	getAnnotCount      func(uintptr) int32
	getAnnot           func(uintptr, int32) uintptr
	removeAnnot        func(uintptr, int32) int32
	closeAnnot         func(uintptr)
	annotSubtype       func(uintptr) int32
	annotGetRect       func(uintptr, *pdfRect) int32
	annotSetRect       func(uintptr, *pdfRect) int32
	annotGetColor      func(uintptr, int32, *uint32, *uint32, *uint32, *uint32) int32
	annotSetColor      func(uintptr, int32, uint32, uint32, uint32, uint32) int32
	annotGetBorder     func(uintptr, *float32, *float32, *float32) int32
	annotSetBorder     func(uintptr, float32, float32, float32) int32
	annotGetFlags      func(uintptr) int32
	annotSetFlags      func(uintptr, int32) int32
	annotGetString     func(uintptr, *byte, *uint16, cLong) cLong
	annotSetString     func(uintptr, *byte, *uint16) int32
	annotSetAP         func(uintptr, int32, *uint16) int32
	annotSetQuad       func(uintptr, uintptr, *pdfQuadPoints) int32
	annotAppendQuad    func(uintptr, *pdfQuadPoints) int32
	annotCountQuads    func(uintptr) uintptr
	annotGetQuad       func(uintptr, uintptr, *pdfQuadPoints) int32
	annotAddInkStroke  func(uintptr, *pdfPoint, uintptr) int32
	annotRemoveInkList func(uintptr) int32
	annotGetInkCount   func(uintptr) cLong
	annotGetInkPath    func(uintptr, cLong, *pdfPoint, cLong) cLong
	annotGetLine       func(uintptr, *pdfPoint, *pdfPoint) int32
	annotObjSupported  func(int32) int32
	annotAppendObj     func(uintptr, uintptr) int32
	annotObjCount      func(uintptr) int32
	annotRemoveObj     func(uintptr, int32) int32
	createPath         func(float32, float32) uintptr
	createRectObj      func(float32, float32, float32, float32) uintptr
	pathMoveTo         func(uintptr, float32, float32) int32
	pathLineTo         func(uintptr, float32, float32) int32
	pathBezierTo       func(uintptr, float32, float32, float32, float32, float32, float32) int32
	pathClose          func(uintptr) int32
	pathDrawMode       func(uintptr, int32, int32) int32
	objSetFill         func(uintptr, uint32, uint32, uint32, uint32) int32
	objSetStroke       func(uintptr, uint32, uint32, uint32, uint32) int32
	objSetStrokeW      func(uintptr, float32) int32
	objSetLineCap      func(uintptr, int32) int32
	objSetLineJoin     func(uintptr, int32) int32
	objDestroy         func(uintptr)
	createTextObj      func(uintptr, uintptr, float32) uintptr
	loadStandardFont   func(uintptr, *byte) uintptr
	loadFont           func(uintptr, *byte, uint32, int32, int32) uintptr
	textSetText        func(uintptr, *uint16) int32
	closeFont          func(uintptr)
	objTransform       func(uintptr, float64, float64, float64, float64, float64, float64)
	generateContent    func(uintptr) int32
	setPageRotation    func(uintptr, int32)
	setMediaBox        func(uintptr, float32, float32, float32, float32)
	setCropBox         func(uintptr, float32, float32, float32, float32)
	newPage            func(uintptr, int32, float64, float64) uintptr
	movePages          func(uintptr, *int32, cLong, int32) int32
	flattenPage        func(uintptr, int32) int32
	getMetaText        func(uintptr, *byte, *uint16, cLong) cLong

	// Content insertion and AcroForm symbols.
	newImageObj          func(uintptr) uintptr
	imageSetBitmap       func(*uintptr, int32, uintptr, uintptr) int32
	imageLoadJpegInline  func(*uintptr, int32, uintptr, *fileAccess) int32
	imageSetMatrix       func(uintptr, float64, float64, float64, float64, float64, float64) int32
	pageInsertObj        func(uintptr, uintptr)
	pageRemoveObj        func(uintptr, uintptr) int32
	initFormFill         func(uintptr, *formFillInfo) uintptr
	exitFormFill         func(uintptr)
	fflDraw              func(uintptr, uintptr, uintptr, int32, int32, int32, int32, int32, int32)
	formAfterLoadPage    func(uintptr, uintptr)
	formBeforeClosePage  func(uintptr, uintptr)
	formMouseMove        func(uintptr, uintptr, int32, float64, float64) int32
	formLButtonDown      func(uintptr, uintptr, int32, float64, float64) int32
	formLButtonUp        func(uintptr, uintptr, int32, float64, float64) int32
	formKeyDown          func(uintptr, uintptr, int32, int32) int32
	formChar             func(uintptr, uintptr, int32, int32) int32
	formReplaceSel       func(uintptr, uintptr, *uint16)
	formGetSelectedText  func(uintptr, uintptr, *uint16, cLong) cLong
	formSelectAll        func(uintptr, uintptr) int32
	formKillFocus        func(uintptr) int32
	formSetFocusedAnnot  func(uintptr, uintptr) int32
	formSetIndexSelected func(uintptr, uintptr, int32, int32) int32
	annotFormType        func(uintptr, uintptr) int32
	annotFormName        func(uintptr, uintptr, *uint16, cLong) cLong
	annotFormAltName     func(uintptr, uintptr, *uint16, cLong) cLong
	annotFormValue       func(uintptr, uintptr, *uint16, cLong) cLong
	annotFormExportVal   func(uintptr, uintptr, *uint16, cLong) cLong
	annotFormFlags       func(uintptr, uintptr) int32
	annotIsChecked       func(uintptr, uintptr) int32
	annotOptionCount     func(uintptr, uintptr) int32
	annotOptionLabel     func(uintptr, uintptr, int32, *uint16, cLong) cLong
	annotOptionSelected  func(uintptr, uintptr, int32) int32
}

type library struct {
	symbol  func(string, any) error
	address func(string) (uintptr, error)
	close   func()
}

var (
	ErrUnsupported = errors.New("unsupported PDFium platform")
	ErrLibrary     = errors.New("PDFium library unavailable")
	mu             = &nativeGate{Cond: sync.Cond{L: new(sync.Mutex)}}
	engines        = make(map[string]*Engine)
)

func LibraryName() (string, error) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		switch runtime.GOOS {
		case "darwin":
			return "libpdfium.dylib", nil
		case "linux":
			return "libpdfium.so", nil
		case "windows":
			return "pdfium.dll", nil
		}
	}
	return "", fmt.Errorf("%w: %s/%s", ErrUnsupported, runtime.GOOS, runtime.GOARCH)
}

func LoadEngine(path string) (*Engine, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: expected an absolute path", ErrLibrary)
	}
	mu.Lock()
	defer mu.Unlock()
	if e := engines[path]; e != nil {
		return e, nil
	}
	e, err := loadEngine(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLibrary, err)
	}
	engines[path] = e
	return e, nil
}

func loadEngine(path string) (*Engine, error) {
	lib, err := openLibrary(path)
	if err != nil {
		return nil, fmt.Errorf("load PDFium: %w", err)
	}
	e := new(Engine)
	if err := e.bindLoaders(lib); err != nil {
		lib.close()
		return nil, err
	}
	for _, symbol := range e.symbols() {
		if err := lib.symbol(symbol.name, symbol.fn); err != nil {
			lib.close()
			return nil, fmt.Errorf("missing PDFium symbol %s: %w", symbol.name, err)
		}
	}
	for _, symbol := range e.optionalSymbols() {
		_ = lib.symbol(symbol.name, symbol.fn)
	}
	e.initLibrary()
	return e, nil
}

func (e *Engine) optionalSymbols() []binding {
	return []binding{
		{"FPDFBookmark_GetFirstChild", &e.bookmarkFirst},
		{"FPDFBookmark_GetNextSibling", &e.bookmarkNext},
		{"FPDFBookmark_GetTitle", &e.bookmarkTitle},
		{"FPDFBookmark_GetDest", &e.bookmarkDest},
		{"FPDFBookmark_GetAction", &e.bookmarkAction},
		{"FPDFText_FindStart", &e.findStart},
		{"FPDFText_FindNext", &e.findNext},
		{"FPDFText_FindPrev", &e.findPrev},
		{"FPDFText_GetSchResultIndex", &e.findIndex},
		{"FPDFText_GetSchCount", &e.findCount},
		{"FPDFText_FindClose", &e.findClose},
		{"FPDFText_CountRects", &e.countTextRects},
		{"FPDFText_GetRect", &e.getTextRect},
		{"FPDF_RenderPageBitmap_Start", &e.renderStart},
		{"FPDF_RenderPage_Continue", &e.renderContinue},
		{"FPDF_RenderPage_Close", &e.renderClose},
		{"FPDFPage_CountObjects", &e.pageObjectCount},
		{"FPDFPage_GetObject", &e.pageObject},
		{"FPDFPageObj_GetBounds", &e.objectBounds},
		{"FPDFPageObj_GetIsActive", &e.objectActive},
		{"FPDFText_GetLooseCharBox", &e.looseCharBox},
		{"FPDFText_GetCharAngle", &e.charAngle},
		{"FPDFPage_GetRotation", &e.pageRotation},
		{"FPDF_CreateNewDocument", &e.createDocument},
		{"FPDF_SaveAsCopy", &e.saveAsCopy},
		{"FPDF_SaveWithVersion", &e.saveWithVersion},
		{"FPDF_ImportPagesByIndex", &e.importPagesByIndex},
		{"FPDFPage_Delete", &e.deletePage},
		{"FPDFPage_GetMediaBox", &e.getMediaBox},
		{"FPDFPage_GetCropBox", &e.getCropBox},
		{"FPDFPage_CreateAnnot", &e.createAnnot},
		{"FPDFPage_GetAnnotCount", &e.getAnnotCount},
		{"FPDFPage_GetAnnot", &e.getAnnot},
		{"FPDFPage_RemoveAnnot", &e.removeAnnot},
		{"FPDFPage_CloseAnnot", &e.closeAnnot},
		{"FPDFAnnot_GetSubtype", &e.annotSubtype},
		{"FPDFAnnot_GetRect", &e.annotGetRect},
		{"FPDFAnnot_SetRect", &e.annotSetRect},
		{"FPDFAnnot_GetColor", &e.annotGetColor},
		{"FPDFAnnot_SetColor", &e.annotSetColor},
		{"FPDFAnnot_GetBorder", &e.annotGetBorder},
		{"FPDFAnnot_SetBorder", &e.annotSetBorder},
		{"FPDFAnnot_GetFlags", &e.annotGetFlags},
		{"FPDFAnnot_SetFlags", &e.annotSetFlags},
		{"FPDFAnnot_GetStringValue", &e.annotGetString},
		{"FPDFAnnot_SetStringValue", &e.annotSetString},
		{"FPDFAnnot_SetAP", &e.annotSetAP},
		{"FPDFAnnot_SetAttachmentPoints", &e.annotSetQuad},
		{"FPDFAnnot_AppendAttachmentPoints", &e.annotAppendQuad},
		{"FPDFAnnot_CountAttachmentPoints", &e.annotCountQuads},
		{"FPDFAnnot_GetAttachmentPoints", &e.annotGetQuad},
		{"FPDFAnnot_AddInkStroke", &e.annotAddInkStroke},
		{"FPDFAnnot_RemoveInkList", &e.annotRemoveInkList},
		{"FPDFAnnot_GetInkListCount", &e.annotGetInkCount},
		{"FPDFAnnot_GetInkListPath", &e.annotGetInkPath},
		{"FPDFAnnot_GetLine", &e.annotGetLine},
		{"FPDFAnnot_IsObjectSupportedSubtype", &e.annotObjSupported},
		{"FPDFAnnot_AppendObject", &e.annotAppendObj},
		{"FPDFAnnot_GetObjectCount", &e.annotObjCount},
		{"FPDFAnnot_RemoveObject", &e.annotRemoveObj},
		{"FPDFPageObj_CreateNewPath", &e.createPath},
		{"FPDFPageObj_CreateNewRect", &e.createRectObj},
		{"FPDFPath_MoveTo", &e.pathMoveTo},
		{"FPDFPath_LineTo", &e.pathLineTo},
		{"FPDFPath_BezierTo", &e.pathBezierTo},
		{"FPDFPath_Close", &e.pathClose},
		{"FPDFPath_SetDrawMode", &e.pathDrawMode},
		{"FPDFPageObj_SetFillColor", &e.objSetFill},
		{"FPDFPageObj_SetStrokeColor", &e.objSetStroke},
		{"FPDFPageObj_SetStrokeWidth", &e.objSetStrokeW},
		{"FPDFPageObj_SetLineCap", &e.objSetLineCap},
		{"FPDFPageObj_SetLineJoin", &e.objSetLineJoin},
		{"FPDFPageObj_Destroy", &e.objDestroy},
		{"FPDFPageObj_CreateTextObj", &e.createTextObj},
		{"FPDFText_LoadStandardFont", &e.loadStandardFont},
		{"FPDFText_LoadFont", &e.loadFont},
		{"FPDFText_SetText", &e.textSetText},
		{"FPDFFont_Close", &e.closeFont},
		{"FPDFPageObj_Transform", &e.objTransform},
		{"FPDFPage_GenerateContent", &e.generateContent},
		{"FPDFPage_SetRotation", &e.setPageRotation},
		{"FPDFPage_SetMediaBox", &e.setMediaBox},
		{"FPDFPage_SetCropBox", &e.setCropBox},
		{"FPDFPage_New", &e.newPage},
		{"FPDF_MovePages", &e.movePages},
		{"FPDFPage_Flatten", &e.flattenPage},
		{"FPDF_GetMetaText", &e.getMetaText},
		{"FPDFPageObj_NewImageObj", &e.newImageObj},
		{"FPDFImageObj_SetBitmap", &e.imageSetBitmap},
		{"FPDFImageObj_LoadJpegFileInline", &e.imageLoadJpegInline},
		{"FPDFImageObj_SetMatrix", &e.imageSetMatrix},
		{"FPDFPage_InsertObject", &e.pageInsertObj},
		{"FPDFPage_RemoveObject", &e.pageRemoveObj},
		{"FPDFDOC_InitFormFillEnvironment", &e.initFormFill},
		{"FPDFDOC_ExitFormFillEnvironment", &e.exitFormFill},
		{"FPDF_FFLDraw", &e.fflDraw},
		{"FORM_OnAfterLoadPage", &e.formAfterLoadPage},
		{"FORM_OnBeforeClosePage", &e.formBeforeClosePage},
		{"FORM_OnMouseMove", &e.formMouseMove},
		{"FORM_OnLButtonDown", &e.formLButtonDown},
		{"FORM_OnLButtonUp", &e.formLButtonUp},
		{"FORM_OnKeyDown", &e.formKeyDown},
		{"FORM_OnChar", &e.formChar},
		{"FORM_ReplaceSelection", &e.formReplaceSel},
		{"FORM_GetSelectedText", &e.formGetSelectedText},
		{"FORM_SelectAllText", &e.formSelectAll},
		{"FORM_ForceToKillFocus", &e.formKillFocus},
		{"FORM_SetFocusedAnnot", &e.formSetFocusedAnnot},
		{"FORM_SetIndexSelected", &e.formSetIndexSelected},
		{"FPDFAnnot_GetFormFieldType", &e.annotFormType},
		{"FPDFAnnot_GetFormFieldName", &e.annotFormName},
		{"FPDFAnnot_GetFormFieldAlternateName", &e.annotFormAltName},
		{"FPDFAnnot_GetFormFieldValue", &e.annotFormValue},
		{"FPDFAnnot_GetFormFieldExportValue", &e.annotFormExportVal},
		{"FPDFAnnot_GetFormFieldFlags", &e.annotFormFlags},
		{"FPDFAnnot_IsChecked", &e.annotIsChecked},
		{"FPDFAnnot_GetOptionCount", &e.annotOptionCount},
		{"FPDFAnnot_GetOptionLabel", &e.annotOptionLabel},
		{"FPDFAnnot_IsOptionSelected", &e.annotOptionSelected},
	}
}

type binding struct {
	name string
	fn   any
}

func (e *Engine) symbols() []binding {
	return []binding{
		{"FPDF_InitLibrary", &e.initLibrary},
		{"FPDF_CloseDocument", &e.closeDocument},
		{"FPDF_GetPageCount", &e.pageCount},
		{"FPDF_GetDocUserPermissions", &e.userPermissions},
		{"FPDF_GetPageSizeByIndexF", &e.pageSize},
		{"FPDF_LoadPage", &e.loadPage},
		{"FPDF_ClosePage", &e.closePage},
		{"FPDFBitmap_CreateEx", &e.createBitmap},
		{"FPDFBitmap_FillRect", &e.fillBitmap},
		{"FPDFBitmap_Destroy", &e.destroyBitmap},
		{"FPDF_RenderPageBitmap", &e.renderBitmap},
		{"FPDF_PageToDevice", &e.pageToDevice},
		{"FPDFText_LoadPage", &e.loadText},
		{"FPDFText_ClosePage", &e.closeText},
		{"FPDFText_CountChars", &e.charCount},
		{"FPDFText_GetCharBox", &e.charBox},
		{"FPDFText_GetText", &e.getText},
		{"FPDFLink_Enumerate", &e.nextLink},
		{"FPDFLink_GetAnnotRect", &e.linkRect},
		{"FPDFLink_GetDest", &e.linkDest},
		{"FPDFLink_GetAction", &e.linkAction},
		{"FPDFAction_GetType", &e.actionType},
		{"FPDFAction_GetDest", &e.actionDest},
		{"FPDFAction_GetURIPath", &e.actionURI},
		{"FPDFDest_GetDestPageIndex", &e.destPage},
		{"FPDFDest_GetView", &e.destView},
		{"FPDFDest_GetLocationInPage", &e.destLocation},
		{"FPDF_GetPageBoundingBox", &e.pageBounds},
		{"FPDFLink_LoadWebLinks", &e.loadWebLinks},
		{"FPDFLink_CloseWebLinks", &e.closeWebLinks},
		{"FPDFLink_CountWebLinks", &e.webLinkCount},
		{"FPDFLink_GetURL", &e.webLinkURL},
		{"FPDFLink_CountRects", &e.webRectCount},
		{"FPDFLink_GetRect", &e.webRect},
	}
}
