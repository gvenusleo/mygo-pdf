# Embed MyGo PDF

[简体中文](../zh-CN/usage.md)

## Add the package

From your MyGo application's module directory, add MyGo PDF as a Go dependency. Keep your existing `mygo.json` and build commands.

```sh
go get github.com/gvenusleo/mygo-pdf/pdf@latest
```

## Mount the viewer

Create the viewer once on its window's UI thread and keep it with the host's window state. The example below takes PDF bytes the host already has. Call `newPreview` on the main thread from the application's window setup, such as its `App.WhenReady` callback. `mygo.NewWindow` and `pdf.NewViewer` both run on the main thread, and `ui.View` mounts after `newPreview` returns.

```go
import (
    "context"

    "github.com/egoist/mygo"
    "github.com/egoist/mygo/ui"
    "github.com/gvenusleo/mygo-pdf/pdf"
)

func newPreview(ctx context.Context, data []byte) (*mygo.Window, error) {
    var viewer *pdf.Viewer
    window := mygo.NewWindow(mygo.WindowOptions{
        Title: "PDF Preview",
        Content: ui.View(func() {
            viewer.View()
        }),
    })
    var err error
    viewer, err = pdf.NewViewer(window, pdf.Options{MinZoom: 0.75, MaxZoom: 6})
    if err != nil {
        window.Close()
        return nil, err
    }
    viewer.LoadBytes(ctx, data, pdf.OpenDocument)
    return window, nil
}
```

To embed in an existing window, keep the `Viewer` in that window's state and call `View()` from the desired pane. The viewer automatically tracks changes to its parent bounds.

## Run the host

Run `mygo dev` or `mygo build` as usual. The Go import activates discovery of the [plugin manifest](../../internal/pdfium/mygo-plugin.json). MyGo selects and verifies PDFium for the target, then bundles the library and its license notices with the host. Importing the package is the only registration step.

For direct `go run` or custom packaging, set `Options.LibraryPath` to the native library's absolute path. Include its notices when distributing the library yourself.

## Load and refresh a PDF

| Input | API and lifetime |
| --- | --- |
| Bytes already in memory | Pass an immutable slice to `LoadBytes`. Allocate new bytes for subsequent edits. |
| A stable local file or snapshot | Open it and get its size off the UI thread. Call `LoadReaderAt` on the UI thread and keep the source readable and stable until the returned release channel closes. Wait and close the file in a background goroutine. |

Use `OpenDocument` to switch documents and `RefreshDocument` for a new revision of the same document. Refresh preserves the old viewport until the replacement is ready. A failed or canceled refresh retains the displayed document. Use a snapshot or immutable bytes if another process rewrites the source in place. The limits are 256 MiB and 100,000 pages per document.

Watch `State.Err` for `errors.Is(err, pdf.ErrPassword)`. After the host prompts for a password, retry with `LoadOptions.Password` through `LoadBytesWithOptions` or with a freshly opened reader through `LoadReaderAt`. [File opening and retry example](../../examples/viewer/open.go)

## Build host controls

The viewer draws the scrollable PDF and handles selection, links, the context menu and accessibility. The host supplies its own toolbar, search field and outline panel. Subscribe with `OnChange` to keep controls in sync with `State`. Both the callback and unsubscribe run on the window's UI thread. Page numbers are one-based, with zero for an empty viewer.

| Control | Viewer API |
| --- | --- |
| Page, zoom, fit and rotation | `GoToPage`, `SetZoom`, `SetFit`, `SetRotation` |
| Bookmarks | `ReadOutline` returns an `OutlineResult` on the UI thread (guaranteed to fire once a non-zero request ID is returned, with `ErrDocumentClosed` on document switch or close). Render its `Entries` in the host and pass the selected entry back to `GoToOutline`. |
| Metadata | `ReadMetadata` reads standard `/Info` dictionary fields (`Title`, `Author`, `Subject`, `Keywords`, `Creator`, `Producer`, dates) and delivers `DocumentMetadata` on the UI thread (reporting `ctx.Err()` or `ErrDocumentClosed` if canceled or closed). |
| Search | `Find` navigates to the next or previous match. Read `State.Find` for progress and results, and call `ClearFind` to clear the highlight. |
| Selection & menu | `CopySelection` copies the active text selection. Set `Options.ContextMenu` to replace or suppress the built-in read-only right-click menu. |
| Host overlays | Set `Options.Overlay` to mount host-owned UI over the scrollable canvas (empty areas pass pointer events through). Map page coordinates and scale reactively with `Viewer.PageRectToOverlay`. |
| External actions | Use `Options.OnLink` for validated external URLs. Use `Options.OpenExternal` and `Options.CanOpenExternal` for the default menu's open-file item. |

Set `Options.MinZoom` and `Options.MaxZoom` when creating the viewer. Each bound is relative to the current fit scale. The bounds must be between 2^-24 and 8, and the range must contain `1`. A zero field uses that bound's default (`0.5` or `4`). The limits apply to gestures, commands and PDF destinations. Read `State.MinZoom` and `State.MaxZoom` to disable host zoom controls at the limits.

Set `Options.Labels` or use `ChineseLabels()` to customize the viewer's built-in labels. The viewer closes with its window. To remove it earlier, call `Close` on the UI thread and wait on `Done` off that thread if you need to wait for native resources to be released.

## Edit and save a PDF

Set `Options.Editable: true` when creating the viewer, then obtain the UI-thread editor handle with `viewer.Editor()`. Read-only viewers leave `Editable` false and incur no editing overhead.

| Capability | Editor API |
| --- | --- |
| Interactive tools and style | `SetTool` (`ToolSelect`, `ToolHighlight`, `ToolUnderline`, `ToolStrikeout`, `ToolNote`, `ToolInk`, `ToolLine`, `ToolRect`, `ToolCircle`, `ToolArrow`, `ToolTextBox`, `ToolImage`, `ToolCrop`), `SetPendingImage`, `ClearPendingImage`, `CancelCrop`, `ToolStyle`, `SetToolStyle` (non-zero `Color.A` is applied verbatim), `SelectAnnotation`, `SelectedAnnotation`, `DuplicateSelected`, `SetHiddenAnnotation`, `EditingText` (AcroForm text focus), `DeleteSelected`, plus `Options.OnEditAnnotation` for host-owned text/note editing UI |
| Annotations | `ReadAnnotations`, `HighlightSelection`, `AddAnnotation`, `UpdateAnnotation`, `DeleteAnnotation` |
| Page operations | `RotatePages`, `CropPage`, `ApplyCrop`, `CancelCrop`, `ResetCrop`, `InsertBlankPage`, `DeletePages`, `MovePages`, `ImportPages`, `ImportPagesReaderAt`, `FlattenPage` |
| Content insertion | `InsertText` (set `Options.FontResolver` to return standalone `.ttf` bytes—not `.ttc` collections or CFF `.otf`—invoked on the worker thread), `InsertImage` (accepts `image.Image` or PNG/JPEG bytes, preserving transparency and raw JPEG data) |
| Interactive forms (AcroForm) | Click and type directly in `ToolSelect` (supporting `Cmd/Ctrl+A/C/X/V`, `Backspace`, `Shift+Space`, multiline `Enter` and IME text commits), or use `ReadFormFields` (`Index`, `ExportValue`) and `SetFormField` (`WidgetIndex` for radio groups, `SelectedIndices` for multi-select list boxes; pass non-nil `[]int{}` to clear all selections) |
| Undo, redo and saving | `Undo`, `Redo`, `Save`, `ExportPages`, `MarkSaved(saveID)` |

Track `State.HasSelection` and `State.Edit` (`Dirty`, `CanUndo`, `CanRedo`, `CanModify`, `CanAssemble`, `CanAnnotate`, `CanFillForms`, `Dragging`, `Tool`, `Selected`, `SelectedPage`, `HasPendingCrop`, `HasPendingImage`, `Revision`, `Err`) through `OnChange`. Mutation methods reject disallowed edits synchronously with `ErrPermission` before queueing worker work. `Save` and `ExportPages` execute in FIFO order after any queued edits and stream bytes to a caller-provided `io.Writer` without mutating the loaded input source. Once `Save`, `ExportPages`, `ReadAnnotations`, `ReadFormFields`, `ReadMetadata` or `ReadOutline` returns a non-zero request ID, its callback is guaranteed to run on the UI thread (with an error such as `ctx.Err()` or `ErrDocumentClosed` on cancellation, document switch or closure). To overwrite a local file opened with `LoadReaderAt`, stream the serialized bytes to a temporary file first; on POSIX systems you can atomically rename over the target while keeping the open file descriptor and call `MarkSaved(saveID)` to preserve undo history, whereas on Windows you must detach the reader (for example by switching to `LoadBytes` with `RefreshDocument`), wait for the release channel, and then rename. Passing `saveID` to `MarkSaved(saveID)` ensures concurrent edits made during saving remain marked dirty.

See the [standalone example](../../examples/viewer) for a complete host with file selection, a toolbar, editing tools, bookmarks, search, atomic saving and a password prompt.
