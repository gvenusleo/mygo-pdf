package main

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func readerChrome(system *ui.Theme) ui.Theme {
	theme := *system
	if theme.Dark {
		theme.Background = s.Hex("#0d0d0d")
		theme.Surface = s.Hex("#191919")
		theme.SurfaceHover = s.Hex("#222222")
		theme.SurfacePressed = s.Hex("#2c2c2c")
		theme.Border = s.Hex("#303030")
		theme.Text = s.Hex("#ededed")
		theme.TextMuted = s.Hex("#a1a1a1")
	} else {
		theme.Background = s.Hex("#ffffff")
		theme.Surface = s.Hex("#fafafa")
		theme.SurfaceHover = s.Hex("#f1f1f1")
		theme.SurfacePressed = s.Hex("#e8e8e8")
		theme.Border = s.Hex("#e0e0e0")
		theme.Text = s.Hex("#171717")
		theme.TextMuted = s.Hex("#626262")
	}
	theme.Accent, theme.AccentText = theme.Text, theme.Background
	theme.AccentHover = theme.Accent.Mix(theme.AccentText, 0.12)
	theme.AccentPressed = theme.Accent.Mix(theme.AccentText, 0.2)
	theme.InactiveAccent = theme.Accent
	theme.Radius, theme.FontSize = 6, 13
	return theme
}
