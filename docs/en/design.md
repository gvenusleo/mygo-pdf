# MyGo PDF design

[简体中文](../zh-CN/design.md)

The viewer owns document display, navigation and optional in-memory editing. The host supplies PDF bytes or a stable random-access source and owns file monitoring, path authorization, document generation, persistence, export policy and external opening. See the [integration guide](usage.md) for the host API and the [roadmap](plan.md) for upcoming work.

## Packages

| Location | Responsibility |
| --- | --- |
| [`pdf`](../../pdf) | Public viewer and editor API, window-thread state, MyGo view and input, bitmap caches and worker scheduling |
| [`internal/layout`](../../internal/layout) | Page size indexing, viewport geometry and reading positions |
| [`internal/pdfium`](../../internal/pdfium) | PDFium loading, platform ABI, native handles, rasterization, metadata extraction, editing, forms and saving |
| [`internal/render`](../../internal/render) | Shared page dimensions, raster keys, whole-page resolution limits and cache budgets |
| [`cmd/pdfium-resources`](../../cmd/pdfium-resources) | Verify and prepare the native libraries and notices |
| [`examples/viewer`](../../examples/viewer) | Host-side file opening, toolbar and editing controls, atomic saving and embedded preview |

The public package uses the three internal packages. `internal/layout` and `internal/pdfium` share types from `internal/render` and have no MyGo dependency.

## Window and worker

Each viewer belongs to one window. The UI thread owns the viewport, current generation, caches and callbacks. Viewport layout and placement submit demand for the current viewport. The worker reads the document and renders pixels off the UI thread, then publishes results through `Window.Update`. The UI checks the request or displayed generation and, for rendering, the current raster demand before applying the result. `OnChange` runs after state is committed, and a callback can clear, close or reload the viewer.

A refresh prepares the visible pages of a candidate document before replacing the displayed layout and bitmaps together. A previously measured view checks its current geometry before committing a refresh. An unsuccessful refresh retains the displayed document. For an explicit page selection, the reported page remains selected until the vertical scroll offset changes. The viewport center then determines the page, with the nearest page selected when the center falls in a gap.

## PDFium lifetime and scheduling

PDFium calls are serialized within the process. Bytes stay pinned while the native document can read them. Reader-backed documents share a purego callback and use a registered source token. The callback reads into a temporary native buffer, and read errors belong to the operation that triggered them. Each open document may retain one idle page handle across consecutive tiles and geometry reads on the same page. Page and text handles are released before the document handle. Closing the document precedes unpinning the bytes or signaling that a reader can be released. `Close` stops accepting results and returns immediately. `Done` signals that the worker has released the native document.

Progressive rendering yields at PDFium pause points and checks cancellation before resuming. Visible work has priority over prefetch across windows. A canceled prefetch waiting to resume joins the foreground queue in arrival order to release its native handles. The process allows four active native rasters, with one slot reserved for visible work. An in-flight native call must return before its resources can be released. A library override without progressive symbols uses synchronous rendering.

## Page geometry and rendering

Byte-backed documents measure all page dimensions before opening. Reader-backed documents measure the opening viewport and estimate the other dimensions until they are read. A segment tree tracks page extents and fit maxima. Explicit navigation and visible pages get priority, then the neighboring page is measured and prefetched before the remaining scan. Updates retain the reading anchor. Each page raster uses exact dimensions.

Zoom is a multiplier of the current fit scale. Each viewer has a fixed zoom range supplied by its host at creation. Zero option values select 0.5 and 4. The range must include 1 so fit and reset remain available. The API accepts bounds from 2^-24 to 8. The upper limit keeps a standard wheel step usable near the end of long documents with typical page sizes. Invalid ranges are rejected before binding to the window. Programmatic zoom, input and PDF destinations share the same limits.

The viewer updates layout and preserves the pointer anchor as continuous zoom input arrives. It updates the bounds of existing accessible links and removes links that leave the viewport. On pages without focus, it waits until the gesture settles to create new link nodes. It paints cached page bitmaps and requests fit-scale previews for missing visible pages. During sustained gestures, it may upgrade a low-resolution whole-page preview if the target scale is substantially higher and sharper tiles leave gaps in the viewport. A touchpad scroll-zoom gesture settles immediately when the fingers lift or cancel (`ScrollEnded` / `ScrollCanceled`); otherwise, after 18 ms without a change in zoom, the next frame requests final-resolution rasters. Discrete zoom commands request that resolution on the next frame. Deferred refinements still report `RenderRefining` while previews cover the viewport. When final rendering needs tiles after a zoom input, visible tiles nearest its anchor are requested first and delivered in short frame-paced batches.

The viewer renders missing visible-page bitmaps first, then services visible text and link geometry, visible image refinements and a preview in the scroll direction. During zoom the viewer remaps the last displayed tile grid for each page. It draws old tiles only where the new tile grid has gaps. A whole-page preview fills the rest. A complete new viewport or a final whole-page bitmap replaces the temporary imagery. Uniform opaque tiles are painted as solid fills without allocating textures or consuming tile cache bytes, and tile boundaries snap to the device pixel grid. When the tile cache needs space, it evicts offscreen tiles and tiles that no longer fill a gap before visible fallback tiles. The whole-page bitmap and text and link geometry caches have separate budgets of 24 MiB and 8 MiB, while the tile cache budget scales with the viewport's device-pixel area between a 40 MiB floor and a 128 MiB cap so large high-DPI windows keep full native resolution. Document bytes, in-flight bitmaps and native memory are accounted for separately. The [performance report](performance.md) documents the workloads and measurements.

The layout, selection, links, destinations and search highlights share page coordinates. Viewer rotation is relative to the intrinsic orientation and uses clockwise quarter turns. A new document resets that rotation, while refresh preserves it. Existing page previews rotate while matching rasters are prepared.

## Navigation and accessibility

Internal destinations support `XYZ`, `Fit`, `FitH`, `FitV`, `FitR`, `FitB`, `FitBH` and `FitBV`. Destination zoom follows the viewer's zoom limits. Bounding-box modes estimate the content extent within the crop box, using the cropped page when bounds are unavailable or empty. An explicit null `FitH` or `FitV` coordinate is treated as zero because PDFium exposes a numeric value. In `XYZ`, omitted axes or zoom retain the corresponding relative position or scale.

Outline entries are scoped to the viewer and displayed generation. Search navigates to one match at a time and wraps around the document. New loads cancel outline and search work. Navigation to an unmeasured page waits for its size. A failed size read is reported through `State.Err` for a page or outline jump, or through `State.Find.Err` with the active match cleared for a search.

Visible pages expose their page number, up to 8 KiB of accessible text per page where permitted, and focusable links. Keyboard and assistive activation share the pointer link routing. Text extraction follows PDFium's ordering and permission flags, and search highlights keep ordinary copying subject to those permissions.

## Editing and saving

Editing is opt-in through `Options.Editable`. When disabled, the viewer skips edit state, annotation indexing and form-fill initialization so read-only rendering and memory budgets are unchanged. When enabled, `Viewer.Editor` exposes an editor handle bound to the viewer's UI thread and current document generation. Standard `/Info` dictionary fields can also be read asynchronously on any viewer via `Viewer.ReadMetadata` (PDFium's C API exposes metadata reading only).

Editing coordinates use 1-based page numbers and displayed page points (`PagePoint` and `PageRect`, origin at the page's intrinsic top-left corner, y downward, before temporary viewer rotation). `internal/pdfium` owns the bidirectional transform between displayed page points and PDF user space across intrinsic page rotations, inherited media boxes and crop boxes.

Interactive editing keeps pointer gestures responsive on the UI thread by painting temporary strokes, handles, boxes, image previews and crop frames in a targeted per-page overlay without blocking on PDFium. Product-level chrome—including text/note input boxes, font/size pickers, hover cards, toolbars and custom right-click menus (`Options.ContextMenu`)—belongs to the host via `Options.OnEditAnnotation`, `Options.Overlay`, `Viewer.PageRectToOverlay` and `Editor.SetHiddenAnnotation`. Background annotation indexing runs in a replaceable low-priority worker slot so scrolling and tile rendering keep priority. On commit, the worker applies the edit under the process-wide PDFium gate and returns affected page indices or a page map. Per-page raster keys carry a page revision (`render.Key.Revision`) so editing one page invalidates only that page's bitmaps, tiles and metadata while keeping its previous bitmap visible until the updated frame lands. Structural page changes remap untouched page caches, clear stale search/navigation state, reset the form-fill environment and rebuild layout while preserving the reading anchor.

Annotations use cryptographically random identifiers stored in the PDF `/NM` entry and include text markups (highlight, underline, strikeout), notes, ink strokes, lines, rectangles, circles, arrows, free-text boxes and movable/resizable image stamps. Because PDFium supports page-object appearance building only on `Ink` and `Stamp` annotations, newly created vector shapes, text boxes and image stamps are stored as appearance-backed `Stamp` annotations with independent stroke and fill alpha while preserving existing appearance streams on third-party `Line` and `Stamp` annotations when moved or resized. Page operations support persistent rotation, cropping (materializing inherited `/MediaBox` bounds before narrowing `/CropBox`), blank-page insertion, deletion, reordering, importing pages from another PDF, exporting page subsets and flattening. Content insertion supports text (with per-document cached standalone `.ttf` fonts resolved on the worker thread via `Options.FontResolver`) and RGBA/encoded images (with raw JPEG pass-through and opaque BGRx encoding). Interactive AcroForm fields initialize PDFium's form-fill environment lazily on editable documents, cache per-page widget presence to avoid scanning every tile render, forward pointer, keyboard, clipboard (`Cmd/Ctrl+A/C/X/V`) and text-input/IME events, and overlay `FPDF_FFLDraw` only on pages containing widgets.

Undo and redo share one bounded history stack across annotations, page operations, content insertion and form values. Directly reversible operations record inverse values, while destructive operations (deleting pages, deleting pre-existing annotations, flattening or inserting/importing pages) back up only the affected pages into a private in-memory stash document via `FPDF_ImportPagesByIndex`. Releasing a document closes annotations, page handles, cached font handles, the form-fill environment, the main document and the stash document in strict order before unpinning bytes or signaling reader release.

`Editor.Save` and `Editor.ExportPages` serialize through `FPDF_SaveAsCopy` or `FPDF_SaveWithVersion` to a caller-provided `io.Writer` without modifying the input source. Once `Save`, `ExportPages`, `ReadAnnotations`, `ReadFormFields` or `ReadMetadata` returns a non-zero request ID, its callback is guaranteed to fire on the UI thread (with an error if canceled, superseded by a document switch or closed). Pass the save request ID to `Editor.MarkSaved(saveID)` so concurrent edits arriving after a save starts keep `Dirty` set. For reader-backed local files, the host writes to a temporary file and replaces the original after releasing or swapping the reader handle. Editing enforces document permission flags (including ISO 32000-1 bit 11 `CanAssemble` for page assembly) and reports `Dirty`, `CanUndo`, `CanRedo`, permission flags, `Dragging`, `Tool`, `Selected`, `HasPendingCrop` and `HasPendingImage` through `State` and `OnChange`.

## Native resources

The [plugin manifest](../../internal/pdfium/mygo-plugin.json) lives next to its PDFium bindings. MyGo discovers it through the host's imports and verifies the library and notices before bundling them. The viewer loads the bundled library at runtime. See [running the host](usage.md#run-the-host) and the [PDFium asset update procedure](development.md#update-pdfium-assets).

## Design references

- MyGo's upstream PDF proposal informed the viewer lifecycle and preview behavior. [MyGo PDF proposal](https://github.com/egoist/mygo/pull/124)
- PDFium's progressive interface provides pause points for native rendering. pdfrx shows the use of a controller for page navigation, zoom and viewport state. [Progressive rendering API](https://pdfium.googlesource.com/pdfium/+/refs/heads/chromium/8179/public/fpdf_progressive.h) · [pdfrx controller](https://github.com/espresso3389/pdfrx/blob/5476a917729fade064e0d8af279554db72644c11/packages/pdfrx/lib/src/widgets/pdf_viewer.dart#L6360)
- PDF.js reuses the current image during zoom. React-PDF leaves composition and controls to the host. [PDF.js zoom](https://github.com/mozilla/pdf.js/blob/3471ae1691e1d08cbe7ae2a751259bbfdda3acf1/web/pdf_viewer.js#L1605) · [PDF.js rendering queue](https://github.com/mozilla/pdf.js/blob/3471ae1691e1d08cbe7ae2a751259bbfdda3acf1/web/pdf_rendering_queue.js#L104) · [React-PDF Page API](https://github.com/wojtekmaj/react-pdf/blob/bb19ba0dd2e5cfe3d3a813f104811d0ff50c9203/packages/react-pdf/README.md#page)
