package tui

import (
	"io"
	"os"
	"sync"
)

// ---------------------------------------------------------
// Synchronized output (DEC private mode 2026)
// ---------------------------------------------------------

// Bubble Tea v1's standardRenderer builds the whole screen diff into one buffer per flush and calls Write once;
// but a terminal may paint after receiving only part of it, tearing the screen (new top, old bottom).
// Wrapping each Write in CSI ?2026h / CSI ?2026l makes supporting terminals (Windows Terminal,
// iTerm2, kitty, WezTerm, Ghostty, Alacritty, foot, ...) present it as a batch; others ignore both sequences.
//
// Begin and end go out in the same Write, so a begin is never left without its end:
// on interruption or panic the terminal stops at most after the last complete Write.
// Even if a write only partly succeeds, supporting terminals end synchronized mode on their own after a timeout (usually about 150ms-1s).
// Unsupporting terminals (macOS Terminal.app, old tmux/screen, Linux console) ignore the sequences,
// so there is no off switch. tea's startup and shutdown sequences (alt screen, cursor, mouse) are wrapped in pairs too, harmlessly.
const (
	syncBegin = "\x1b[?2026h"
	syncEnd   = "\x1b[?2026l"
)

// syncTarget is the interface tea uses to detect a TTY (same as charmbracelet/x/term.File):
// tea gets Fd via output.(term.File) to detect a terminal, read the window size and enable VT processing on Windows,
// so the wrapper must still provide Read, Write, Close and Fd.
type syncTarget interface {
	io.ReadWriteCloser
	Fd() uintptr
}

// SyncOutput wraps each Write in synchronized-output sequences, for tea.WithOutput.
//
// It deliberately does not embed *os.File: *os.File has WriteString and tea's renderer sends control sequences
// with io.WriteString, which would bypass Write here.
type SyncOutput struct {
	f   syncTarget
	mu  sync.Mutex // guards buf and keeps writes from different goroutines from interleaving
	buf []byte
}

// NewSyncOutput wraps f (usually os.Stdout), keeping Fd so tea detects the terminal as usual.
func NewSyncOutput(f *os.File) *SyncOutput {
	return &SyncOutput{f: f}
}

// Write sends syncBegin + p + syncEnd as one underlying Write; the returned n counts only p's bytes.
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

	// convert to the caller's byte count: subtract the leading sequence, capped at len(p)
	n = min(max(n-len(syncBegin), 0), len(p))
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// Read forwards to the underlying file (tea only requires it to exist via the term.File interface).
func (s *SyncOutput) Read(p []byte) (int, error) { return s.f.Read(p) }

// Close forwards to the underlying file.
func (s *SyncOutput) Close() error { return s.f.Close() }

// Fd returns the underlying file's descriptor so tea can detect the TTY and get the window size.
func (s *SyncOutput) Fd() uintptr { return s.f.Fd() }
