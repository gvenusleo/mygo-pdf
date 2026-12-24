package pdf

import (
	"image"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/gvenusleo/mygo-pdf/internal/pdfium"
	"github.com/gvenusleo/mygo-pdf/internal/render"
)

// PagePoint is a point in displayed page coordinates (points, top-left origin,
// y downward, in the page's intrinsic orientation before temporary viewer rotation).
type PagePoint struct{ X, Y float32 }

// PageRect is a rectangle in displayed page coordinates (points, top-left origin, y downward).
type PageRect struct{ X, Y, W, H float32 }

// PageQuad holds four corners of a markup region in displayed page coordinates:
// [top-left, top-right, bottom-left, bottom-right].
type PageQuad [4]PagePoint

// PageSize holds page dimensions in PDF points (width, height).
type PageSize struct{ Width, Height float32 }

// RGBA holds an 8-bit sRGBA color used by annotations and inserted content.
type RGBA struct{ R, G, B, A uint8 }

// AnnotationID uniquely identifies an annotation within a document (persisted in PDF /NM).
type AnnotationID string

// AnnotationKind classifies supported PDF annotations.
type AnnotationKind uint8

const (
	AnnotationUnknown AnnotationKind = iota
	AnnotationHighlight
	AnnotationUnderline
	AnnotationStrikeout
	AnnotationNote
	AnnotationInk
	AnnotationRect
	AnnotationCircle
	AnnotationLine
	AnnotationArrow
	AnnotationTextBox
	AnnotationImage
)

// MarkupKind selects a text-markup annotation kind.
type MarkupKind uint8

const (
	MarkupHighlight MarkupKind = iota
	MarkupUnderline
	MarkupStrikeout
)

// Tool selects the active interactive editing tool.
type Tool uint8

const (
	ToolSelect Tool = iota
	ToolHighlight
	ToolUnderline
	ToolStrikeout
	ToolNote
	ToolInk
	ToolRect
	ToolCircle
	ToolLine
	ToolArrow
	ToolTextBox
	ToolImage
	ToolCrop
)

// ToolStyle configures visual defaults for interactive markup and drawing tools
// (Highlight, Underline, Strikeout, Note, Ink, Rect, Circle, Line, Arrow).
// A zero Color (A == 0) selects each tool's built-in semantic default color.
// When Color.A > 0, Color is applied verbatim without overriding its alpha channel.
type ToolStyle struct {
	Color       RGBA
	FillColor   RGBA
	HasFill     bool
	StrokeWidth float32
}

// DefaultToolStyle returns balanced defaults for interactive markup and drawing.
// Its zero Color uses each tool's built-in semantic color until a caller sets an explicit color.
func DefaultToolStyle() ToolStyle {
	return ToolStyle{
		StrokeWidth: 2,
	}
}

// EditRequest describes a user-initiated request to create or edit a text or
// note annotation delivered to [Options.OnEditAnnotation].
type EditRequest struct {
	// Page is the 1-based page number.
	Page int
	// Kind is [AnnotationTextBox] or [AnnotationNote].
	Kind AnnotationKind
	// Rect is the target annotation rectangle in displayed page coordinates.
	Rect PageRect
	// Annotation is non-nil when editing an existing annotation (or a newly
	// created [AnnotationNote]), and nil when creating a new [AnnotationTextBox].
	Annotation *Annotation
}

// EditState is a comparable snapshot of the viewer's editing state reported in [State.Edit].
type EditState struct {
	Enabled         bool
	Revision        uint64
	Dirty           bool
	CanUndo         bool
	CanRedo         bool
	CanModify       bool
	CanAssemble     bool
	CanAnnotate     bool
	CanFillForms    bool
	Dragging        bool
	Tool            Tool
	Selected        AnnotationID
	SelectedPage    int
	HasPendingCrop  bool
	HasPendingImage bool
	Err             error
}

// Annotation describes an existing PDF annotation in displayed page coordinates.
// Page is 1-based.
type Annotation struct {
	ID          AnnotationID
	Page        int
	Kind        AnnotationKind
	Rect        PageRect
	Color       RGBA
	FillColor   RGBA
	HasFill     bool
	StrokeWidth float32
	FontSize    float32
	FontFamily  string
	Contents    string
	Quads       []PageQuad
	Strokes     [][]PagePoint
	LineStart   PagePoint
	LineEnd     PagePoint
	Editable    bool
}

// AnnotationSpec defines a new annotation to add to a page.
type AnnotationSpec struct {
	Kind        AnnotationKind
	Rect        PageRect
	Color       RGBA
	FillColor   RGBA
	HasFill     bool
	StrokeWidth float32
	FontSize    float32
	FontFamily  string
	Contents    string
	Quads       []PageQuad
	Strokes     [][]PagePoint
	LineStart   PagePoint
	LineEnd     PagePoint
	Image       image.Image
	ImageData   []byte
}

// AnnotationPatch updates non-nil fields of an existing annotation.
type AnnotationPatch struct {
	Rect        *PageRect
	Color       *RGBA
	FillColor   *RGBA
	HasFill     *bool
	StrokeWidth *float32
	FontSize    *float32
	FontFamily  *string
	Contents    *string
	Strokes     *[][]PagePoint
	LineStart   *PagePoint
	LineEnd     *PagePoint
}

// SaveOptions controls how [Editor.Save] and [Editor.ExportPages] serialize PDFs.
type SaveOptions struct {
	// Incremental appends an incremental update when true; otherwise writes a clean copy.
	// Ignored by [Editor.ExportPages], which always writes a clean standalone PDF.
	Incremental bool
	// Version optionally sets the PDF version multiplied by 10 (for example, 17 for PDF 1.7).
	Version int
}

// Editor returns the editing handle bound to v, or nil when [Options.Editable] is false.
func (v *Viewer) Editor() *Editor {
	if v == nil || v.closed {
		return nil
	}
	return v.editor
}

func toPDFiumPoint(p PagePoint) pdfium.PagePoint   { return pdfium.PagePoint{X: p.X, Y: p.Y} }
func fromPDFiumPoint(p pdfium.PagePoint) PagePoint { return PagePoint{X: p.X, Y: p.Y} }
func toPDFiumRect(r PageRect) pdfium.PageRect      { return pdfium.PageRect{X: r.X, Y: r.Y, W: r.W, H: r.H} }
func fromPDFiumRect(r pdfium.PageRect) PageRect    { return PageRect{X: r.X, Y: r.Y, W: r.W, H: r.H} }
func toPDFiumRGBA(c RGBA) pdfium.RGBA              { return pdfium.RGBA{R: c.R, G: c.G, B: c.B, A: c.A} }
func fromPDFiumRGBA(c pdfium.RGBA) RGBA            { return RGBA{R: c.R, G: c.G, B: c.B, A: c.A} }
func toRenderPageSize(sz PageSize) render.PageSize {
	return render.PageSize{Width: sz.Width, Height: sz.Height}
}
func fromRenderPageSize(sz render.PageSize) PageSize {
	return PageSize{Width: sz.Width, Height: sz.Height}
}

func toPDFiumQuads(src []PageQuad) []pdfium.PageQuad {
	if len(src) == 0 {
		return nil
	}
	out := make([]pdfium.PageQuad, len(src))
	for i, q := range src {
		out[i] = pdfium.PageQuad{toPDFiumPoint(q[0]), toPDFiumPoint(q[1]), toPDFiumPoint(q[2]), toPDFiumPoint(q[3])}
	}
	return out
}

func fromPDFiumQuads(src []pdfium.PageQuad) []PageQuad {
	if len(src) == 0 {
		return nil
	}
	out := make([]PageQuad, len(src))
	for i, q := range src {
		out[i] = PageQuad{fromPDFiumPoint(q[0]), fromPDFiumPoint(q[1]), fromPDFiumPoint(q[2]), fromPDFiumPoint(q[3])}
	}
	return out
}

func toPDFiumStrokes(src [][]PagePoint) [][]pdfium.PagePoint {
	if len(src) == 0 {
		return nil
	}
	out := make([][]pdfium.PagePoint, len(src))
	for i, st := range src {
		dst := make([]pdfium.PagePoint, len(st))
		for j, p := range st {
			dst[j] = toPDFiumPoint(p)
		}
		out[i] = dst
	}
	return out
}

func fromPDFiumStrokes(src [][]pdfium.PagePoint) [][]PagePoint {
	if len(src) == 0 {
		return nil
	}
	out := make([][]PagePoint, len(src))
	for i, st := range src {
		dst := make([]PagePoint, len(st))
		for j, p := range st {
			dst[j] = fromPDFiumPoint(p)
		}
		out[i] = dst
	}
	return out
}

func kindToSubtype(kind AnnotationKind) (st pdfium.AnnotationSubtype, arrow, isImg bool) {
	switch kind {
	case AnnotationHighlight:
		return pdfium.AnnotHighlight, false, false
	case AnnotationUnderline:
		return pdfium.AnnotUnderline, false, false
	case AnnotationStrikeout:
		return pdfium.AnnotStrikeout, false, false
	case AnnotationNote:
		return pdfium.AnnotText, false, false
	case AnnotationInk:
		return pdfium.AnnotInk, false, false
	case AnnotationRect:
		return pdfium.AnnotSquare, false, false
	case AnnotationCircle:
		return pdfium.AnnotCircle, false, false
	case AnnotationLine:
		return pdfium.AnnotLine, false, false
	case AnnotationArrow:
		return pdfium.AnnotLine, true, false
	case AnnotationTextBox:
		return pdfium.AnnotFreeText, false, false
	case AnnotationImage:
		return pdfium.AnnotStamp, false, true
	default:
		return pdfium.AnnotUnknown, false, false
	}
}

func subtypeToKind(st pdfium.AnnotationSubtype, arrow, isImg bool) AnnotationKind {
	if isImg {
		return AnnotationImage
	}
	if arrow {
		return AnnotationArrow
	}
	switch st {
	case pdfium.AnnotHighlight:
		return AnnotationHighlight
	case pdfium.AnnotUnderline:
		return AnnotationUnderline
	case pdfium.AnnotStrikeout:
		return AnnotationStrikeout
	case pdfium.AnnotText:
		return AnnotationNote
	case pdfium.AnnotInk:
		return AnnotationInk
	case pdfium.AnnotSquare:
		return AnnotationRect
	case pdfium.AnnotCircle:
		return AnnotationCircle
	case pdfium.AnnotLine:
		return AnnotationLine
	case pdfium.AnnotFreeText:
		return AnnotationTextBox
	default:
		return AnnotationUnknown
	}
}

func fromPDFiumAnnotation(a pdfium.Annotation) Annotation {
	return Annotation{
		ID:          AnnotationID(a.ID),
		Page:        a.Page + 1,
		Kind:        subtypeToKind(a.Subtype, a.Arrow, a.IsImage),
		Rect:        fromPDFiumRect(a.Rect),
		Color:       fromPDFiumRGBA(a.Color),
		FillColor:   fromPDFiumRGBA(a.Interior),
		HasFill:     a.HasInterior,
		StrokeWidth: a.StrokeWidth,
		FontSize:    a.FontSize,
		FontFamily:  a.FontFamily,
		Contents:    a.Contents,
		Quads:       fromPDFiumQuads(a.Quads),
		Strokes:     fromPDFiumStrokes(a.Strokes),
		LineStart:   fromPDFiumPoint(a.LineStart),
		LineEnd:     fromPDFiumPoint(a.LineEnd),
		Editable:    a.Editable,
	}
}

func toPDFiumAnnotation(id AnnotationID, pageIndex int, spec AnnotationSpec) (pdfium.Annotation, bool) {
	st, arrow, isImg := kindToSubtype(spec.Kind)
	if st == pdfium.AnnotUnknown {
		return pdfium.Annotation{}, false
	}
	return pdfium.Annotation{
		ID:          string(id),
		Page:        pageIndex,
		Subtype:     st,
		Rect:        toPDFiumRect(spec.Rect),
		Color:       toPDFiumRGBA(spec.Color),
		Interior:    toPDFiumRGBA(spec.FillColor),
		HasInterior: spec.HasFill,
		StrokeWidth: spec.StrokeWidth,
		FontSize:    spec.FontSize,
		FontFamily:  spec.FontFamily,
		Contents:    spec.Contents,
		Quads:       toPDFiumQuads(spec.Quads),
		Strokes:     toPDFiumStrokes(spec.Strokes),
		LineStart:   toPDFiumPoint(spec.LineStart),
		LineEnd:     toPDFiumPoint(spec.LineEnd),
		HasLine:     spec.Kind == AnnotationArrow || spec.Kind == AnnotationLine,
		Arrow:       arrow,
		IsImage:     isImg,
		Image:       spec.Image,
		ImageData:   slices.Clone(spec.ImageData),
		Editable:    true,
	}, true
}

func cloneStrokes(src [][]PagePoint) [][]PagePoint {
	if len(src) == 0 {
		return nil
	}
	out := make([][]PagePoint, len(src))
	for i, s := range src {
		out[i] = slices.Clone(s)
	}
	return out
}

func clonePatch(p AnnotationPatch) AnnotationPatch {
	out := AnnotationPatch{}
	if p.Rect != nil {
		out.Rect = new(*p.Rect)
	}
	if p.Color != nil {
		out.Color = new(*p.Color)
	}
	if p.FillColor != nil {
		out.FillColor = new(*p.FillColor)
	}
	if p.HasFill != nil {
		out.HasFill = new(*p.HasFill)
	}
	if p.StrokeWidth != nil {
		out.StrokeWidth = new(*p.StrokeWidth)
	}
	if p.FontSize != nil {
		out.FontSize = new(*p.FontSize)
	}
	if p.FontFamily != nil {
		out.FontFamily = new(*p.FontFamily)
	}
	if p.Contents != nil {
		out.Contents = new(*p.Contents)
	}
	if p.Strokes != nil {
		cloned := cloneStrokes(*p.Strokes)
		out.Strokes = &cloned
	}
	if p.LineStart != nil {
		out.LineStart = new(*p.LineStart)
	}
	if p.LineEnd != nil {
		out.LineEnd = new(*p.LineEnd)
	}
	return out
}

func rgbaToStyleColor(c RGBA) s.Color {
	return s.RGBA(c.R, c.G, c.B, float32(c.A)/255)
}

// viewToPagePoint converts page-node local coordinates (DIPs, after viewer rotation)
// into displayed page points (before temporary viewer rotation).
func (v *Viewer) viewToPagePoint(page int, x, y float32, bounds ui.Rect) PagePoint {
	if bounds.W <= 0 || bounds.H <= 0 || page < 0 || page >= len(v.pages) {
		return PagePoint{}
	}
	norm := rotatedPoint(pdfium.Point{X: x / bounds.W, Y: y / bounds.H}, -v.rotation)
	size := v.layout.Geometry.Size(page)
	return PagePoint{X: norm.X * size.Width, Y: norm.Y * size.Height}
}

// pageToViewPoint converts displayed page points into page-node local coordinates (DIPs).
func (v *Viewer) pageToViewPoint(page int, pt PagePoint, bounds ui.Rect) (float32, float32) {
	if page < 0 || page >= len(v.pages) {
		return 0, 0
	}
	size := v.layout.Geometry.Size(page)
	if size.Width <= 0 || size.Height <= 0 {
		return 0, 0
	}
	norm := rotatedPoint(pdfium.Point{X: pt.X / size.Width, Y: pt.Y / size.Height}, v.rotation)
	return bounds.X + norm.X*bounds.W, bounds.Y + norm.Y*bounds.H
}

// pageToViewRect converts a displayed page rectangle into page-node local DIPs.
func (v *Viewer) pageToViewRect(page int, r PageRect, bounds ui.Rect) ui.Rect {
	x0, y0 := v.pageToViewPoint(page, PagePoint{X: r.X, Y: r.Y}, bounds)
	x1, y1 := v.pageToViewPoint(page, PagePoint{X: r.X + r.W, Y: r.Y + r.H}, bounds)
	left, right := min(x0, x1), max(x0, x1)
	top, bottom := min(y0, y1), max(y0, y1)
	return ui.Rect{X: left, Y: top, W: right - left, H: bottom - top}
}

// invalidatePages bumps the per-page revision for each edited page and preserves
// existing tiles in tilePreviews (alongside the previous whole-page bitmap) so
// edited pages transition cleanly without flashing blank or blurry.
func (v *Viewer) invalidatePages(pages []int) {
	v.invalidatePagesWithText(pages, false)
	v.redraw()
}

func (v *Viewer) invalidatePagesWithText(pages []int, evictText bool) {
	if len(pages) == 0 || len(v.pages) == 0 {
		return
	}
	if len(v.pageRev) < len(v.pages) {
		grown := make([]uint64, len(v.pages))
		copy(grown, v.pageRev)
		v.pageRev = grown
	}
	dirty := make(map[int]struct{}, len(pages))
	keepPreview := make(map[rasterKey]struct{})
	for _, p := range pages {
		if p < 0 || p >= len(v.pages) {
			continue
		}
		// Snapshot currently rendered tiles into tilePreviews before bumping pageRev so
		// tile-mode pages stay sharp until the updated revision tiles arrive.
		var rendered []rasterKey
		for _, k := range v.tileKeysForPage(p) {
			if v.tiles[k].frame != nil {
				rendered = append(rendered, k)
			}
		}
		if len(rendered) > 0 {
			v.rememberTileGrid(p, rendered)
		}
		for _, k := range v.tilePreviews[p] {
			if v.tiles[k].frame != nil {
				keepPreview[k] = struct{}{}
			}
		}
		v.pageRev[p]++
		dirty[p] = struct{}{}
		v.evictPageErrors(p, evictText)
		if v.hasSelection && p >= v.selection.First.Page && p <= v.selection.Last.Page {
			v.hasSelection = false
		}
	}
	for key := range v.tiles {
		if _, hit := dirty[key.Page]; hit {
			if _, keep := keepPreview[key]; !keep {
				v.removeTile(key)
			}
		}
	}
	v.tileRev++
}

func (v *Viewer) evictPageErrors(p int, evictText bool) {
	if entry, ok := v.cache[p]; ok && entry.err != nil {
		entry.failed, entry.err = rasterKey{}, nil
		v.cache[p] = entry
	}
	if evictText {
		if entry, ok := v.metadata[p]; ok {
			v.metadataBytes -= entry.bytes
			delete(v.metadata, p)
			v.metadataOrder = slices.DeleteFunc(v.metadataOrder, func(idx int) bool { return idx == p })
		}
	}
	if v.findMatch != nil && v.findMatch.Page == p {
		v.findMatch = nil
		v.findState.Page = 0
	}
}

// repaintPageOverlay repaints a single mounted page node without forcing a full
// viewport relayout, keeping high-frequency drag and ink gestures smooth.
func (v *Viewer) repaintPageOverlay(page int) {
	if v.mounted && v.document != 0 {
		if node := v.pageNodes[pageNodeKey{v.document, page}]; node != nil && node.el.Valid() {
			node.el.Repaint()
			v.notify()
			return
		}
	}
	v.redraw()
}
