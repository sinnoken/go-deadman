package tui

import "golang.org/x/sys/windows"

// consoleCP 回傳主控台的輸出代碼頁；沒有主控台（例如輸出被導向）或呼叫失敗時回傳 0
func consoleCP() uint32 {
	cp, err := windows.GetConsoleOutputCP()
	if err != nil {
		return 0
	}
	return cp
}
