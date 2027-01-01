package export

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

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
