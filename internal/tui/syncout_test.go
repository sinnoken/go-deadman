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

// recTarget 記錄每次底層 Write，可模擬只寫入一部分
type recTarget struct {
	mu     sync.Mutex
	writes [][]byte
	limit  int // >0 時每次最多寫入 limit 位元組並回傳 err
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

// tea 以 term.File（Read/Write/Close/Fd）判斷 TTY，SyncOutput 必須符合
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

// io.WriteString 不可繞過 Write（tea 的 renderer.execute 用它送出控制序列）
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
		{limit: 3, err: boom, wantN: 0, want: boom},                             // 連開頭序列都沒寫完
		{limit: len(syncBegin) + 2, err: boom, wantN: 2, want: boom},            // 寫了 p 的前 2 個位元組
		{limit: len(syncBegin) + 5, err: nil, wantN: 5, want: nil},              // p 寫完但結束序列沒寫完：n 不超過 len(p)
		{limit: len(syncBegin) + 4, err: nil, wantN: 4, want: io.ErrShortWrite}, // 底層沒回報錯誤也要回報短寫入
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
	// Read 轉給底層：已關閉的寫入端不可讀
	if _, err := s.Read(make([]byte, 1)); err == nil {
		t.Fatal("Read 應轉給底層檔案並回報錯誤")
	}
}

// quitModel 畫出固定文字後立刻結束
type quitModel struct{}

func (quitModel) Init() tea.Cmd                       { return tea.Quit }
func (quitModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return quitModel{}, nil }
func (quitModel) View() string                        { return "sync-frame-ok" }

// runSyncProgram 以全螢幕模式跑一次 tea.Program，輸出經 SyncOutput；ctx 逾時代表卡住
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

// 每一次 renderer 的寫入都是完整的一對同步序列，畫面內容照常送出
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
		// 結束時 tea 會離開全螢幕並顯示游標；最後一次寫入是其中之一
		t.Errorf("最後一次寫入 = %q，應為還原終端機狀態的序列", last)
	}
}

// 經真正的 *os.File（管線，非 TTY）跑完整個 Program：不會卡住，序列成對且依序出現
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
	// 去掉成對的序列後不可殘留任何同步序列，且開頭與結尾都是完整的一對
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
