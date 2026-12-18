//go:build !windows

package tui

// consoleCP 只在 Windows 有意義；其他平台沒有主控台代碼頁，回傳 0
func consoleCP() uint32 { return 0 }
