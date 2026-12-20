package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// recTarget records each underlying Write and can simulate a partial write.
type recTarget struct {
	mu     sync.Mutex
	writes [][]byte
	limit  int // when > 0, each write takes at most limit bytes and returns err
	err    error
}

func (r *recTarget) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.limit > 0 && len(p) > r.limit {
		r.writes = append(r.writes, bytes.Clone(p[:r.limit]))
		return r.limit, r.err
	}
	r.writes = append(r.writes, bytes.Clone(p))
	return len(p), nil
}

func (r *recTarget) Read([]byte) (int, error) { return 0, io.EOF }
func (r *recTarget) Close() error             { return nil }
func (r *recTarget) Fd() uintptr              { return ^uintptr(0) }

func (r *recTarget) all() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writes
}

// tea detects a TTY via term.File (Read/Write/Close/Fd); SyncOutput must satisfy it.
var _ syncTarget = (*SyncOutput)(nil)

func TestSyncOutputBracketsEachWrite(t *testing.T) {
	rec := &recTarget{}
	s := &SyncOutput{f: rec}
	inputs := []string{"\x1b[H frame one\r\n", "x", "\x1b[?25l"}
	for _, in := range inputs {
		n, err := s.Write([]byte(in))
		if err != nil || n != len(in) {
			t.Fatalf("Write(%q) = %d, %v", in, n, err)
		}
	}
	got := rec.all()
	if len(got) != len(inputs) {
		t.Fatalf("底層 Write 次數 = %d，應為 %d", len(got), len(inputs))
	}
	for i, in := range inputs {
		if want := syncBegin + in + syncEnd; string(got[i]) != want {
			t.Errorf("write %d = %q，應為 %q", i, got[i], want)
		}
	}
}

func TestSyncOutputEmptyWrite(t *testing.T) {
	rec := &recTarget{}
	s := &SyncOutput{f: rec}
	if n, err := s.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) = %d, %v", n, err)
	}
	if len(rec.all()) != 0 {
		t.Fatal("空寫入不應送出同步序列")
	}
}

// io.WriteString must not bypass Write (tea's renderer.execute sends control sequences with it).
func TestSyncOutputNoStringWriterBypass(t *testing.T) {
	var w io.Writer = NewSyncOutput(os.Stdout)
	if _, ok := w.(io.StringWriter); ok {
		t.Fatal("SyncOutput 不應實作 WriteString，否則 io.WriteString 會繞過同步序列")
	}
	rec := &recTarget{}
	if _, err := io.WriteString(&SyncOutput{f: rec}, "seq"); err != nil {
		t.Fatal(err)
	}
	if got := rec.all(); len(got) != 1 || string(got[0]) != syncBegin+"seq"+syncEnd {
		t.Fatalf("io.WriteString 結果 = %q", got)
	}
}

func TestSyncOutputShortWrite(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		limit int
		err   error
		wantN int
		want  error
	}{
		{limit: 3, err: boom, wantN: 0, want: boom},                             // not even the begin sequence was fully written
		{limit: len(syncBegin) + 2, err: boom, wantN: 2, want: boom},            // wrote the first 2 bytes of p
		{limit: len(syncBegin) + 5, err: nil, wantN: 5, want: nil},              // p fully written but the end sequence not: n does not exceed len(p)
		{limit: len(syncBegin) + 4, err: nil, wantN: 4, want: io.ErrShortWrite}, // a short write must be reported even if the underlying writer returned no error
	}
	for _, c := range cases {
		s := &SyncOutput{f: &recTarget{limit: c.limit, err: c.err}}
		n, err := s.Write([]byte("hello"))
		if n != c.wantN || !errors.Is(err, c.want) {
			t.Errorf("limit %d: Write = %d, %v；應為 %d, %v", c.limit, n, err, c.wantN, c.want)
		}
	}
}

func TestSyncOutputPassThrough(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() //nolint:errcheck
	s := NewSyncOutput(w)
	if s.Fd() != w.Fd() {
		t.Fatalf("Fd = %d，應為底層檔案的 %d", s.Fd(), w.Fd())
	}
	if _, err := s.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != syncBegin+"abc"+syncEnd {
		t.Fatalf("管線內容 = %q", got)
	}
	// Read forwards to the underlying file: a closed write end is not readable
	if _, err := s.Read(make([]byte, 1)); err == nil {
		t.Fatal("Read 應轉給底層檔案並回報錯誤")
	}
}

// quitModel draws fixed text and quits immediately.
type quitModel struct{}

func (quitModel) Init() tea.Cmd                       { return tea.Quit }
func (quitModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return quitModel{}, nil }
func (quitModel) View() string                        { return "sync-frame-ok" }

// runSyncProgram runs a tea.Program in alt-screen mode with output through SyncOutput; a ctx timeout means it hung.
func runSyncProgram(t *testing.T, out io.Writer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := tea.NewProgram(quitModel{},
		tea.WithAltScreen(),
		tea.WithOutput(out),
		tea.WithInput(nil),
		tea.WithoutSignalHandler(),
		tea.WithContext(ctx),
	)
	if _, err := p.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// every renderer write is a complete pair of sync sequences, with the screen content sent as usual
func TestSyncOutputTeaProgramWrites(t *testing.T) {
	rec := &recTarget{}
	runSyncProgram(t, &SyncOutput{f: rec})
	writes := rec.all()
	if len(writes) == 0 {
		t.Fatal("沒有任何輸出")
	}
	var frame bool
	for i, w := range writes {
		s := string(w)
		if !strings.HasPrefix(s, syncBegin) || !strings.HasSuffix(s, syncEnd) ||
			strings.Count(s, syncBegin) != 1 || strings.Count(s, syncEnd) != 1 {
			t.Errorf("write %d 不是單一一對同步序列：%q", i, s)
		}
		frame = frame || strings.Contains(s, "sync-frame-ok")
	}
	if !frame {
		t.Error("畫面內容沒有輸出")
	}
	if last := string(writes[len(writes)-1]); !strings.Contains(last, "\x1b[?1049l") && !strings.Contains(last, "\x1b[?25h") {
		// on exit tea leaves the alt screen and shows the cursor; the last write is one of those
		t.Errorf("最後一次寫入 = %q，應為還原終端機狀態的序列", last)
	}
}

// run a whole Program through a real *os.File (a pipe, not a TTY): it does not hang and the sequences appear paired and in order
func TestSyncOutputTeaProgramPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() //nolint:errcheck
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	runSyncProgram(t, NewSyncOutput(w))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out := string(<-done)
	if !strings.Contains(out, "sync-frame-ok") {
		t.Fatalf("輸出沒有畫面內容：%q", out)
	}
	// after removing the pairs no sync sequence may remain, and both start and end are complete pairs
	rest := out
	for rest != "" {
		if !strings.HasPrefix(rest, syncBegin) {
			t.Fatalf("同步序列沒有成對：%q", rest)
		}
		end := strings.Index(rest, syncEnd)
		if end < 0 || strings.Contains(rest[len(syncBegin):end], syncBegin) {
			t.Fatalf("同步序列沒有成對：%q", rest)
		}
		rest = rest[end+len(syncEnd):]
	}
}
