//go:build (darwin || linux || windows) && (amd64 || arm64)

package pdfium

import (
	"unsafe"

	"github.com/ebitengine/purego"
)

func newPauseCallback(fn func(uintptr) uintptr) uintptr { return purego.NewCallback(fn) }

func newFileCallback(fn func(uintptr, cLong, unsafe.Pointer, cLong) uintptr) uintptr {
	return purego.NewCallback(fn)
}

func newWriteCallback(fn func(uintptr, unsafe.Pointer, cLong) uintptr) uintptr {
	return purego.NewCallback(fn)
}

func newFormOnChangeCallback(fn func(uintptr) uintptr) uintptr { return purego.NewCallback(fn) }

func newFormCursorCallback(fn func(uintptr, int32) uintptr) uintptr { return purego.NewCallback(fn) }

func newFormGetPageCallback(fn func(uintptr, uintptr, int32) uintptr) uintptr {
	return purego.NewCallback(fn)
}

func newFormTextFocusCallback(fn func(uintptr, uintptr, cLong, int32) uintptr) uintptr {
	return purego.NewCallback(fn)
}
