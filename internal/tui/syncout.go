package tui

import (
	"io"
	"os"
	"sync"
)

// ---------------------------------------------------------
// 同步輸出（DEC private mode 2026）
// ---------------------------------------------------------

// Bubble Tea v1 的 standardRenderer 每次 flush 把整個畫面的差異組成一個 buffer，
// 只呼叫一次 Write；但終端機收到一半就可能先畫出來，畫面會撕裂（上半是新的、下半是舊的）。
// 在每次 Write 前後加上 CSI ?2026h／CSI ?2026l，支援的終端機（Windows Terminal、
// iTerm2、kitty、WezTerm、Ghostty、Alacritty、foot 等）會整批呈現；不支援的會忽略這兩個序列。
//
// 開始與結束放在同一次 Write 裡送出，所以不會出現「開了沒關」的狀態：
// 程式中斷或 panic 時，終端機最多停在上一次完整的 Write 之後。
// 即使寫入只成功一部分，支援的終端機也會在逾時（通常約 150ms–1s）後自行結束同步模式。
// 不支援的終端機（macOS Terminal.app、舊版 tmux／screen、Linux console）會忽略這兩個序列，
// 所以不提供關閉的選項。tea 啟動與結束時的控制序列（全螢幕、游標、滑鼠）也各自成對包起來，無副作用。
const (
	syncBegin = "\x1b[?2026h"
	syncEnd   = "\x1b[?2026l"
)

// syncTarget 是 tea 用來判斷 TTY 的介面（與 charmbracelet/x/term.File 相同）：
// tea 以 output.(term.File) 取得 Fd 來判斷是否為終端機、讀取視窗大小與在 Windows 開啟 VT 處理，
// 所以包裝後仍要提供 Read、Write、Close 與 Fd。
type syncTarget interface {
	io.ReadWriteCloser
	Fd() uintptr
}

// SyncOutput 把每次 Write 包在同步輸出序列中，供 tea.WithOutput 使用。
//
// 刻意不內嵌 *os.File：*os.File 有 WriteString，而 tea 的 renderer 以 io.WriteString
// 送出控制序列，內嵌的話會繞過這裡的 Write。
type SyncOutput struct {
	f   syncTarget
	mu  sync.Mutex // 保護 buf，並讓不同 goroutine 的寫入不會交錯
	buf []byte
}

// NewSyncOutput 包裝 f（通常是 os.Stdout），保留 Fd 讓 tea 照常偵測終端機
func NewSyncOutput(f *os.File) *SyncOutput {
	return &SyncOutput{f: f}
}

// Write 以一次底層 Write 送出 syncBegin + p + syncEnd；回傳的 n 只計算 p 的位元組數
func (s *SyncOutput) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.buf = append(s.buf[:0], syncBegin...)
	s.buf = append(s.buf, p...)
	s.buf = append(s.buf, syncEnd...)
	n, err := s.f.Write(s.buf)

	// 換算成呼叫端的位元組數：扣掉開頭序列，且不超過 len(p)
	n = min(max(n-len(syncBegin), 0), len(p))
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// Read 轉給底層檔案（tea 只透過 term.File 介面要求它存在）
func (s *SyncOutput) Read(p []byte) (int, error) { return s.f.Read(p) }

// Close 轉給底層檔案
func (s *SyncOutput) Close() error { return s.f.Close() }

// Fd 回傳底層檔案的描述元，讓 tea 判斷 TTY、取得視窗大小
func (s *SyncOutput) Fd() uintptr { return s.f.Fd() }
