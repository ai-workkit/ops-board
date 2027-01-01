package export

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/sketch"
)

const callsGolden = "testdata/endpoint-calls.v1.golden.jsonl"

// 골든 파일은 사람이 고치므로 형식 문서가 적은 합이 맞는지 따로 본다.
func TestCallsGoldenAddsUp(t *testing.T) {
	b, err := os.ReadFile(callsGolden)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	var h struct {
		Rows    int              `json:"rows"`
		Windows []map[string]any `json:"windows"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &h); err != nil {
		t.Fatal(err)
	}
	if h.Rows != len(lines)-1 {
		t.Errorf("rows = %d, 줄 %d개", h.Rows, len(lines)-1)
	}
	calls := map[string]float64{}
	for _, l := range lines[1:] {
		var c struct {
			Caller, Callee sketch.Key
			Start          string  `json:"window_start"`
			Count          float64 `json:"call_count"`
		}
		if err := json.Unmarshal([]byte(l), &c); err != nil {
			t.Fatal(err)
		}
		if sketch.CheckRoute(c.Caller.Route) != nil || sketch.CheckRoute(c.Callee.Route) != nil {
			t.Errorf("라우트 템플릿이 아님: %s", l)
		}
		calls[c.Start] += c.Count
	}
	for _, w := range h.Windows {
		var sum float64
		for k, v := range w {
			if n, ok := v.(float64); ok && k != "received_spans" {
				sum += n
			}
		}
		start, _ := w["window_start"].(string)
		if sum != w["received_spans"] {
			t.Errorf("%s: 칸의 합 %v, received_spans %v", start, sum, w["received_spans"])
		}
		if calls[start] != w["matched_calls"] {
			t.Errorf("%s: call_count의 합 %v, matched_calls %v", start, calls[start], w["matched_calls"])
		}
		delete(calls, start)
	}
	if len(calls) != 0 {
		t.Errorf("머리글에 없는 창: %v", calls)
	}
}

// loadedCalls는 골든 입력을 두 번의 실행에 나눠 넣는다. 호출 하나의 두 끝이 두 파일에 나뉘어 있다.
func loadedCalls(t *testing.T) *sketch.Store {
	t.Helper()
	s, err := sketch.Open(t.Context(), filepath.Join(t.TempDir(), "s.db"), sketch.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, run := range []struct {
		file string
		now  time.Time
	}{{"testdata/calls-spans-1.jsonl", at(2, 6)}, {"testdata/calls-spans-2.jsonl", at(4, 10)}} {
		b, err := os.ReadFile(run.file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.IngestOTLP(t.Context(), bytes.NewReader(b), run.now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MatchCalls(t.Context(), run.now); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestGoldenCallsExport(t *testing.T) {
	var buf bytes.Buffer
	sum, err := WriteCalls(t.Context(), &buf, loadedCalls(t), golden)
	if err != nil {
		t.Fatal(err)
	}
	if sum != (CallsSummary{Rows: 3, Incomplete: 3}) {
		t.Errorf("summary = %+v", sum)
	}
	want, err := os.ReadFile(callsGolden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("골든과 다름\n got: %s\nwant: %s", buf.Bytes(), want)
	}
}

func TestWriteCallsRejectsOptions(t *testing.T) {
	s := loadedCalls(t)
	open, noAsOf, mode := golden, golden, golden
	open.To, noAsOf.AsOf, mode.Mode = at(5, 0), time.Time{}, 0o666
	for name, c := range map[string]struct {
		o    Options
		want error
	}{"open_window": {open, ErrWindowOpen}, "no_as_of": {noAsOf, ErrBadOptions}, "mode": {mode, ErrBadOptions}} {
		dir := t.TempDir()
		if _, err := WriteCallsFile(t.Context(), filepath.Join(dir, "c.jsonl"), s, c.o); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if left := listed(t, dir); len(left) != 0 {
			t.Errorf("%s: 파일이 남음 %v", name, left)
		}
	}
}

func TestWriteCallsFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), CallsFileName(at(4, 0)))
	o := golden
	o.Mode = 0o640
	if _, err := WriteCallsFile(t.Context(), path, loadedCalls(t), o); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != fs.FileMode(0o640) {
		t.Fatal(info, err)
	}
}

func TestPruneFilesRemovesOldCalls(t *testing.T) {
	dir := t.TempDir()
	keep := CallsFileName(at(0, 0))
	if keep != "endpoint-calls.v1.20261221T000000Z.jsonl" {
		t.Fatal(keep)
	}
	touch(t, dir, keep, CallsFileName(at(1, 0)), CallsFileName(at(2, 0)), "endpoint-calls.v2.20261221T010000Z.jsonl")
	n, err := PruneFiles(dir, at(2, 0), FileName(at(4, 0)), keep)
	if err != nil || n != 1 || len(listed(t, dir)) != 3 {
		t.Fatal(n, err, listed(t, dir))
	}
}
