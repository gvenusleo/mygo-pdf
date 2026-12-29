package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/gvenusleo/mygo-pdf/pdf"
)

func (d *demo) importAfter(afterPage int) {
	ed := d.viewer.Editor()
	if ed == nil || d.importing {
		return
	}
	d.importing = true
	window := d.window
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: window, Title: "Import PDF Pages",
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		if err != nil || len(paths) == 0 {
			window.Update(func() {
				d.importing = false
				if err != nil {
					d.readErr.Set(err)
				}
			})
			return
		}
		file, err := os.Open(paths[0])
		var info os.FileInfo
		if err == nil {
			defer file.Close()
			info, err = file.Stat()
		}
		if err == nil && (info.Size() <= 0 || info.Size() > pdf.MaxPDFBytes) {
			err = pdf.ErrLimit
		}
		if err != nil {
			window.Update(func() {
				d.importing = false
				if d.ctx.Err() == nil {
					d.readErr.Set(err)
				}
			})
			return
		}
		lease := make(chan (<-chan struct{}), 1)
		var claimed atomic.Bool
		window.Update(func() {
			d.importing = false
			if d.ctx.Err() != nil || claimed.Swap(true) {
				return
			}
			released, importErr := ed.ImportPagesReaderAt(d.ctx, file, info.Size(), "", nil, afterPage)
			d.runEdit(importErr)
			lease <- released
		})
		select {
		case released := <-lease:
			<-released
		case <-d.ctx.Done():
			if claimed.Swap(true) {
				released := <-lease
				<-released
			}
		}
	}()
}

func (d *demo) save() {
	ed := d.viewer.Editor()
	if ed == nil || d.saving || d.status.Peek().PageCount == 0 {
		return
	}
	if target := d.path.Peek(); target != "" {
		d.saving = true
		d.commitSaveToPath(ed, target)
		return
	}
	d.saveAs()
}

func (d *demo) saveAs() {
	ed := d.viewer.Editor()
	if ed == nil || d.saving || d.status.Peek().PageCount == 0 {
		return
	}
	d.saving = true
	window := d.window
	defaultPath := d.path.Peek()
	if defaultPath == "" {
		defaultPath = d.displayedName.Peek()
	}
	if defaultPath == "" {
		defaultPath = "edited.pdf"
	}
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Save PDF", DefaultPath: defaultPath,
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		window.Update(func() {
			if d.ctx.Err() != nil || err != nil || target == "" {
				d.saving = false
				if err != nil {
					d.readErr.Set(err)
				}
				return
			}
			d.commitSaveToPath(ed, target)
		})
	}()
}

func (d *demo) commitSaveToPath(ed *pdf.Editor, target string) {
	st := d.status.Peek()
	saveDocGen := st.DisplayedGeneration
	openPath := d.path.Peek()
	hasOpenLease := d.openClosed != nil && openPath != ""
	window := d.window

	go func() {
		realTarget, mode, tmp, err := prepareAtomicTempFile(target)
		if err != nil {
			window.Update(func() {
				d.saving = false
				d.readErr.Set(err)
			})
			return
		}
		// On POSIX systems, os.Rename atomically replaces the directory entry while
		// leaving PDFium's open file descriptor pinned to the immutable original inode,
		// preserving Undo/Redo history and concurrent edits. Windows requires detaching
		// the open reader before renaming over the same path.
		needsDetach := runtime.GOOS == "windows" && hasOpenLease && sameFilePath(realTarget, openPath)
		window.Update(func() {
			cur := d.status.Peek()
			if d.ctx.Err() != nil || cur.DisplayedGeneration != saveDocGen {
				d.saving = false
				go cleanupTempFile(tmp)
				return
			}
			saveEditRev := cur.Edit.Revision
			var saveReq uint64
			saveReq = ed.Save(d.ctx, tmp, pdf.SaveOptions{}, func(saveErr error) {
				if saveErr != nil {
					d.saving = false
					d.readErr.Set(saveErr)
					go cleanupTempFile(tmp)
					return
				}
				go d.finalizeAtomicSave(ed, tmp, realTarget, target, mode, saveDocGen, saveEditRev, saveReq, needsDetach)
			})
			if saveReq == 0 {
				d.saving = false
				go cleanupTempFile(tmp)
			}
		})
	}()
}

func (d *demo) finalizeAtomicSave(
	ed *pdf.Editor, tmp *os.File, realTarget, displayTarget string,
	mode fs.FileMode, saveDocGen, saveEditRev, saveReq uint64, needsDetach bool,
) {
	tmpPath := tmp.Name()
	if err := syncAndCloseTempFile(tmp, mode); err != nil {
		d.window.Update(func() {
			d.saving = false
			d.readErr.Set(err)
		})
		return
	}
	if needsDetach {
		if err := d.detachOpenFileForReplace(tmpPath, saveDocGen, saveEditRev); err != nil {
			_ = os.Remove(tmpPath)
			d.window.Update(func() {
				d.saving = false
				if d.ctx.Err() == nil {
					d.readErr.Set(err)
				}
			})
			return
		}
	}
	renameErr := os.Rename(tmpPath, realTarget)
	if renameErr != nil {
		_ = os.Remove(tmpPath)
	}
	d.window.Update(func() {
		d.saving = false
		if renameErr != nil {
			d.readErr.Set(renameErr)
			return
		}
		d.readErr.Set(nil)
		if d.status.Peek().DisplayedGeneration == saveDocGen {
			if !needsDetach {
				ed.MarkSaved(saveReq)
			}
			d.path.Set(displayTarget)
			d.displayedName.Set(filepath.Base(displayTarget))
		}
	})
}

func (d *demo) detachOpenFileForReplace(tmpPath string, saveDocGen, saveEditRev uint64) error {
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return err
	}
	type detachResult struct {
		waitClosed chan struct{}
		failCh     chan error
		err        error
	}
	detached := make(chan detachResult, 1)
	d.window.Update(func() {
		if d.ctx.Err() != nil {
			detached <- detachResult{err: d.ctx.Err()}
			return
		}
		cur := d.status.Peek()
		if cur.DisplayedGeneration != saveDocGen || d.openClosed == nil {
			detached <- detachResult{}
			return
		}
		if cur.Edit.Revision != saveEditRev {
			detached <- detachResult{err: errors.New("document changed while saving; save again to overwrite")}
			return
		}
		waitClosed := d.openClosed
		loadGen := d.viewer.LoadBytes(d.ctx, data, pdf.RefreshDocument)
		if loadGen == 0 {
			detached <- detachResult{err: errors.New("cannot refresh document to detach open file")}
			return
		}
		failCh := make(chan error, 1)
		var unsub func()
		unsub = d.viewer.OnChange(func(st pdf.State) {
			if st.DisplayedGeneration == loadGen {
				unsub()
				return
			}
			if st.RequestGeneration != loadGen || !st.Loading {
				unsub()
				refreshErr := st.Err
				if refreshErr == nil {
					refreshErr = errors.New("refresh failed while detaching open file")
				}
				select {
				case failCh <- refreshErr:
				default:
				}
			}
		})
		d.openClosed = nil
		if d.openCancel != nil {
			d.openCancel()
			d.openCancel = nil
		}
		detached <- detachResult{waitClosed: waitClosed, failCh: failCh}
	})
	select {
	case res := <-detached:
		if res.err != nil {
			return res.err
		}
		if res.waitClosed != nil {
			select {
			case <-res.waitClosed:
			case refreshErr := <-res.failCh:
				return refreshErr
			case <-d.ctx.Done():
				return d.ctx.Err()
			}
		}
		return nil
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

func (d *demo) exportPage(page int) {
	ed := d.viewer.Editor()
	if ed == nil || d.saving {
		return
	}
	d.saving = true
	window := d.window
	openPath := d.path.Peek()
	go func() {
		target, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: "Export Page", DefaultPath: fmt.Sprintf("page-%d.pdf", page),
			Filters: []mygo.FileFilter{{Name: "PDF", Extensions: []string{"pdf"}}},
		})
		if err != nil || target == "" {
			window.Update(func() {
				d.saving = false
				if err != nil {
					d.readErr.Set(err)
				}
			})
			return
		}
		realTarget, mode, tmp, prepErr := prepareAtomicTempFile(target)
		if prepErr == nil && openPath != "" && sameFilePath(realTarget, openPath) {
			cleanupTempFile(tmp)
			prepErr = errors.New("cannot overwrite the currently open PDF when exporting pages")
		}
		if prepErr != nil {
			window.Update(func() {
				d.saving = false
				d.readErr.Set(prepErr)
			})
			return
		}
		window.Update(func() {
			if d.ctx.Err() != nil {
				d.saving = false
				go cleanupTempFile(tmp)
				return
			}
			req := ed.ExportPages(d.ctx, tmp, []int{page}, pdf.SaveOptions{}, func(expErr error) {
				if expErr != nil {
					d.saving = false
					d.readErr.Set(expErr)
					go cleanupTempFile(tmp)
					return
				}
				go func() {
					tmpPath := tmp.Name()
					err := syncAndCloseTempFile(tmp, mode)
					if err == nil {
						if err = os.Rename(tmpPath, realTarget); err != nil {
							_ = os.Remove(tmpPath)
						}
					}
					window.Update(func() {
						d.saving = false
						d.runEdit(err)
					})
				}()
			})
			if req == 0 {
				d.saving = false
				go cleanupTempFile(tmp)
			}
		})
	}()
}

func prepareAtomicTempFile(target string) (realTarget string, mode fs.FileMode, tmp *os.File, err error) {
	realTarget = resolveSaveTarget(target)
	mode = 0o644
	if info, statErr := os.Stat(realTarget); statErr == nil {
		mode = info.Mode().Perm()
	}
	tmp, err = os.CreateTemp(filepath.Dir(realTarget), ".mygo-pdf-*.tmp")
	if err != nil {
		return "", 0, nil, err
	}
	return realTarget, mode, tmp, nil
}

func resolveSaveTarget(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return filepath.Clean(path)
}

func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ia, ib)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func syncAndCloseTempFile(tmp *os.File, mode fs.FileMode) error {
	path := tmp.Name()
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if syncErr != nil {
		_ = os.Remove(path)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return closeErr
	}
	_ = os.Chmod(path, mode)
	return nil
}

func cleanupTempFile(tmp *os.File) {
	if tmp == nil {
		return
	}
	path := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(path)
}

type systemFontCandidate struct {
	family string
	path   string
}

var (
	cjkFontFamilyOnce sync.Once
	cjkFontFamilyName string
)

func systemCJKFontFamily() string {
	cjkFontFamilyOnce.Do(func() {
		for _, c := range systemFontCandidates() {
			if info, err := os.Stat(c.path); err == nil && info.Size() > 0 {
				cjkFontFamilyName = c.family
				return
			}
		}
	})
	return cjkFontFamilyName
}

func systemFontResolver() func(family, sample string) ([]byte, error) {
	var once sync.Once
	var cached []byte
	return func(family, sample string) ([]byte, error) {
		if family == "" && !hasNonASCII(sample) {
			return nil, nil
		}
		once.Do(func() {
			for _, c := range systemFontCandidates() {
				if data, err := os.ReadFile(c.path); err == nil && len(data) > 0 {
					cached = data
					return
				}
			}
		})
		return cached, nil
	}
}

func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func systemFontCandidates() []systemFontCandidate {
	switch runtime.GOOS {
	case "darwin":
		return []systemFontCandidate{
			{family: "Arial Unicode MS", path: "/System/Library/Fonts/Supplemental/Arial Unicode.ttf"},
			{family: "Arial Unicode MS", path: "/Library/Fonts/Arial Unicode.ttf"},
		}
	case "windows":
		return []systemFontCandidate{
			{family: "SimHei", path: `C:\Windows\Fonts\simhei.ttf`},
			{family: "Arial Unicode MS", path: `C:\Windows\Fonts\arialuni.ttf`},
		}
	default:
		// PDFium FPDFText_LoadFont requires standalone TrueType (.ttf), not .ttc collections.
		return []systemFontCandidate{
			{family: "Noto Sans CJK SC", path: "/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttf"},
			{family: "Noto Sans SC", path: "/usr/share/fonts/opentype/noto/NotoSansSC-Regular.ttf"},
			{family: "Noto Sans SC", path: "/usr/share/fonts/truetype/noto/NotoSansSC-Regular.ttf"},
			{family: "Droid Sans Fallback", path: "/usr/share/fonts/truetype/droid/DroidSansFallbackFull.ttf"},
			{family: "WenQuanYi Micro Hei", path: "/usr/share/fonts/truetype/wqy/wqy-microhei.ttf"},
			{family: "Noto Sans", path: "/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf"},
			{family: "DejaVu Sans", path: "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"},
		}
	}
}
