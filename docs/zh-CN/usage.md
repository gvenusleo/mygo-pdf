# 在应用中嵌入 MyGo PDF

[English](../en/usage.md)

## 添加依赖

在 MyGo 应用的模块目录中添加 MyGo PDF 依赖。继续沿用应用的 `mygo.json` 和构建命令。

```sh
go get github.com/gvenusleo/mygo-pdf/pdf@latest
```

## 嵌入查看器

在所属窗口的 UI 线程创建一次查看器，并将其保存在宿主的窗口状态中。下方示例接收宿主已取得的 PDF 字节。请在主线程初始化窗口时调用 `newPreview`，例如在 `App.WhenReady` 回调中调用。`mygo.NewWindow` 与 `pdf.NewViewer` 都在主线程执行，且 `ui.View` 会在 `newPreview` 返回后再挂载。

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

嵌入已有窗口时，将 `Viewer` 保存在该窗口的状态中，在对应的窗格内调用 `View()`。查看器会自动跟踪父容器尺寸变化。

## 运行宿主应用

照常运行 `mygo dev` 或 `mygo build`。MyGo 沿 Go 的导入关系找到[插件清单](../../internal/pdfium/mygo-plugin.json)，选择并校验目标平台的 PDFium 动态库，再随宿主打包动态库及许可声明。导入包即可完成接入。

直接使用 `go run` 或自行打包时，通过 `Options.LibraryPath` 指定原生动态库的绝对路径。自行分发动态库时，请附带许可声明。

## 加载和刷新 PDF

| 输入 | API 与生命周期 |
| --- | --- |
| 已在内存中的字节 | 向 `LoadBytes` 传入不可变切片。之后更新文档时使用新的切片。 |
| 内容稳定的本地文件或快照 | 在 UI 线程之外打开并获取文件大小，在 UI 线程调用 `LoadReaderAt`。保持文件内容稳定且可读，直到返回的释放通道关闭。请在后台 goroutine 等待通道并关闭文件。 |

切换文档时使用 `OpenDocument`，更新同一份文档时使用 `RefreshDocument`。刷新会保留旧视口，直到新画面准备好。刷新失败或取消时，当前文档会保留。如果其他进程会原地重写文件，请使用快照或不可变字节。每份文档最多 256 MiB、100,000 页。

用 `errors.Is(err, pdf.ErrPassword)` 检查 `State.Err` 是否为密码错误。由宿主提示输入密码，再通过 `LoadOptions.Password` 重试。字节输入用 `LoadBytesWithOptions`，文件输入重新打开读取源后调用 `LoadReaderAt`。[打开文件和重试示例](../../examples/viewer/open.go)

## 添加宿主控件

查看器绘制可滚动的 PDF，并处理选字、链接、右键菜单和无障碍。工具栏、搜索框和目录栏由宿主提供。通过 `OnChange` 订阅 `State` 更新，让控件与查看器保持同步。回调和取消订阅函数都在所属窗口的 UI 线程执行。页码从 1 开始，空查看器返回 0。

| 控件 | 查看器 API |
| --- | --- |
| 页码、缩放、适配和旋转 | `GoToPage`、`SetZoom`、`SetFit`、`SetRotation` |
| 书签 | `ReadOutline` 在 UI 线程回调 `OutlineResult`（返回非零请求 ID 后保证触发回调，切换文档或关闭查看器时返回 `ErrDocumentClosed`）。宿主渲染 `Entries`，再把选中的条目传回 `GoToOutline`。 |
| 元数据 | `ReadMetadata` 异步读取标准 `/Info` 元数据字典（标题、作者、主题、关键词、创建程序、生成程序与日期），并在 UI 线程回调 `DocumentMetadata`（取消或关闭时返回 `ctx.Err()` 或 `ErrDocumentClosed`）。 |
| 搜索 | `Find` 跳到下一处或上一处匹配。通过 `State.Find` 读取进度和结果，通过 `ClearFind` 清除高亮。 |
| 选区与右键菜单 | `CopySelection` 复制当前选中文本。设置 `Options.ContextMenu` 可完全替换或禁用内置的默认只读右键菜单。 |
| 宿主覆盖层 | 设置 `Options.Overlay` 可在可滚动页面画布上方挂载宿主 UI（空白处自动透传点击），并用 `Viewer.PageRectToOverlay` 响应式换算页面坐标与缩放比例。 |
| 外部操作 | `Options.OnLink` 处理经过校验的外部链接。用 `Options.OpenExternal` 和 `Options.CanOpenExternal` 在默认右键菜单中提供打开原文件项。 |

创建查看器时可设置 `Options.MinZoom` 和 `Options.MaxZoom`。两个边界都以当前适配比例为基准，须在 2^-24 到 8 之间，且范围必须包含 `1`。字段为零时使用对应的默认值 `0.5` 或 `4`。手势、缩放命令和 PDF 跳转都受此范围限制。宿主可读取 `State.MinZoom` 和 `State.MaxZoom`，在到达边界时禁用缩放控件。

可以设置 `Options.Labels`，或用 `ChineseLabels()` 定制查看器自带的标签。窗口关闭时，查看器也会关闭。要提前移除查看器，请在 UI 线程调用 `Close`。如需确认原生资源已经释放，请在 UI 线程之外等待 `Done`。

## 编辑与保存 PDF

创建查看器时设置 `Options.Editable: true`，即可在 UI 线程通过 `viewer.Editor()` 获取编辑器句柄。只读场景保持默认关闭，不会产生额外的编辑或表单开销。

| 能力 | 编辑器 API |
| --- | --- |
| 交互工具与样式 | `SetTool`（`ToolSelect`、`ToolHighlight`、`ToolUnderline`、`ToolStrikeout`、`ToolNote`、`ToolInk`、`ToolLine`、`ToolRect`、`ToolCircle`、`ToolArrow`、`ToolTextBox`、`ToolImage`、`ToolCrop`）、`SetPendingImage`、`ClearPendingImage`、`CancelCrop`、`ToolStyle`、`SetToolStyle`（非零 `Color.A` 按原值应用）、`SelectAnnotation`、`SelectedAnnotation`、`DuplicateSelected`、`SetHiddenAnnotation`、`EditingText`（AcroForm 文本焦点）、`DeleteSelected`，以及用于宿主自定义文本/便签编辑界面的 `Options.OnEditAnnotation` |
| 批注 | `ReadAnnotations`、`HighlightSelection`、`AddAnnotation`、`UpdateAnnotation`、`DeleteAnnotation` |
| 页面操作 | `RotatePages`、`CropPage`、`ApplyCrop`、`CancelCrop`、`ResetCrop`、`InsertBlankPage`、`DeletePages`、`MovePages`、`ImportPages`、`ImportPagesReaderAt`、`FlattenPage` |
| 内容插入 | `InsertText`（在后台 worker 线程调用 `Options.FontResolver`，需返回独立的 `.ttf` 字节，不支持 `.ttc` 字体集或 CFF `.otf`）、`InsertImage`（支持 `image.Image` 或 PNG/JPEG 字节，保留透明通道并直通原始 JPEG） |
| 交互式表单（AcroForm） | 在 `ToolSelect` 下直接点击并输入（支持 `Cmd/Ctrl+A/C/X/V`、`Backspace`、`Shift+Space`、多行 `Enter` 与输入法提交），或编程调用 `ReadFormFields`（含 `Index`、`ExportValue`）与 `SetFormField`（支持单选框组 `WidgetIndex` 与多选列表框 `SelectedIndices`，传入非 nil 空切片 `[]int{}` 可清空全部选中项） |
| 撤销、重做与保存 | `Undo`、`Redo`、`Save`、`ExportPages`、`MarkSaved(saveID)` |

通过 `OnChange` 观察 `State.HasSelection` 与 `State.Edit`（`Dirty`、`CanUndo`、`CanRedo`、`CanModify`、`CanAssemble`、`CanAnnotate`、`CanFillForms`、`Dragging`、`Tool`、`Selected`、`SelectedPage`、`HasPendingCrop`、`HasPendingImage`、`Revision`、`Err`）。写入方法会在入队前同步校验权限，对受限文档直接返回 `ErrPermission`。`Save` 与 `ExportPages` 会按 FIFO 顺序在已排队的编辑之后执行，并将 PDF 字节流写入调用方提供的 `io.Writer`，不会修改原始输入源。只要 `Save`、`ExportPages`、`ReadAnnotations`、`ReadFormFields`、`ReadMetadata` 或 `ReadOutline` 返回非零请求 ID，其回调保证会在 UI 线程执行（若任务取消、切换文档或查看器关闭，则携带 `ctx.Err()` 或 `ErrDocumentClosed` 等错误返回）。若需覆写经 `LoadReaderAt` 打开的本地文件，应先将字节流式写入临时文件：POSIX 平台可直接原子重命名覆盖目标并保持原文件句柄，同时调用 `MarkSaved(saveID)` 以保留撤销历史；Windows 平台需先脱离读取器（例如用 `LoadBytes` 配合 `RefreshDocument` 切换为内存字节）、等待释放通道关闭后再原子重命名。将 `Save` 返回的请求 ID 传入 `MarkSaved(saveID)` 可确保保存期间并发产生的新编辑仍保持未保存状态。

[独立示例](../../examples/viewer)展示了带文件选择、工具栏、编辑工具栏、书签、搜索、原子保存和密码提示的完整宿主。
