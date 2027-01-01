package export

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/ai-workkit/ops-board/sketch"
)

// CallsSchema는 호출 내보내기 형식의 이름이다. 형식은 docs/design/tasks/ops-board-107.md에 있다.
// 필드를 더하거나 뜻을 바꾸면 v2로 올린다.
const CallsSchema = "ops-board.endpoint_calls.v1"

// CallsSummary는 WriteCalls가 쓴 내용의 요약이다. Incomplete는 빠진 호출이 있는 창의 수다.
type CallsSummary struct{ Rows, Incomplete int }

type callsHeader struct {
	Type             string        `json:"type"`
	Schema           string        `json:"schema"`
	AsOf             string        `json:"as_of"`
	From             string        `json:"from"`
	To               string        `json:"to"`
	RelativeAccuracy float64       `json:"relative_accuracy"`
	CountBasis       string        `json:"count_basis"`
	DurationBasis    string        `json:"duration_basis"`
	Rows             int           `json:"rows"`
	Windows          []callsWindow `json:"windows"`
}

type callsWindow struct {
	Start           string `json:"window_start"`
	End             string `json:"window_end"`
	Received        int64  `json:"received_spans"`
	Matched         int64  `json:"matched_calls"`
	NoParent        int64  `json:"no_parent"`
	Pending         int64  `json:"pending"`
	UnmatchedClient int64  `json:"unmatched_client"`
	UnmatchedCaller int64  `json:"unmatched_caller"`
	ParentNotClient int64  `json:"parent_not_client"`
	CallerNotServer int64  `json:"caller_not_server"`
	RejectedCallee  int64  `json:"rejected_callee"`
	RejectedCaller  int64  `json:"rejected_caller"`
	RejectedChain   int64  `json:"rejected_chain"`
	DroppedLimit    int64  `json:"dropped_limit"`
}

type endpoint struct {
	Service string `json:"service"`
	Method  string `json:"method"`
	Route   string `json:"route"`
}

type callLine struct {
	Type     string   `json:"type"`
	Caller   endpoint `json:"caller"`
	Callee   endpoint `json:"callee"`
	Start    string   `json:"window_start"`
	End      string   `json:"window_end"`
	Revision int64    `json:"revision"`
	Calls    int64    `json:"call_count"`
	P50      float64  `json:"p50_ms"`
}

// WriteCalls는 저장소를 다 읽고 검증한 뒤 쓰기 시작한다.
func WriteCalls(ctx context.Context, w io.Writer, s *sketch.Store, o Options) (CallsSummary, error) {
	if err := o.check(); err != nil {
		return CallsSummary{}, err
	}
	snap, err := s.CallSnapshot(ctx, o.From, o.To)
	if err != nil {
		return CallsSummary{}, err
	}

	sum := CallsSummary{Rows: len(snap.Calls)}
	h := callsHeader{
		Type: "header", Schema: CallsSchema, AsOf: stamp(o.AsOf), From: stamp(o.From), To: stamp(o.To),
		RelativeAccuracy: snap.RelativeAccuracy, CountBasis: "matched_server_spans", DurationBasis: "client_span", Rows: sum.Rows,
	}
	for _, st := range snap.Stats {
		if st.Received == 0 || st.Pending+st.UnmatchedClient+st.UnmatchedCaller+
			st.RejectedCallee+st.RejectedCaller+st.RejectedChain+st.DroppedLimit > 0 {
			sum.Incomplete++
		}
		h.Windows = append(h.Windows, callsWindow{
			Start: stamp(st.Start), End: stamp(st.Start.Add(time.Hour)),
			Received: st.Received, Matched: st.Matched, NoParent: st.NoParent, Pending: st.Pending,
			UnmatchedClient: st.UnmatchedClient, UnmatchedCaller: st.UnmatchedCaller,
			ParentNotClient: st.ParentNotClient, CallerNotServer: st.CallerNotServer,
			RejectedCallee: st.RejectedCallee, RejectedCaller: st.RejectedCaller, RejectedChain: st.RejectedChain,
			DroppedLimit: st.DroppedLimit,
		})
	}

	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(h); err != nil {
		return CallsSummary{}, fmt.Errorf("export: 머리글 쓰기: %w", err)
	}
	for _, c := range snap.Calls {
		line := callLine{
			Type: "call", Caller: endpoint(c.Caller), Callee: endpoint(c.Callee),
			Start: stamp(c.Start), End: stamp(c.Start.Add(time.Hour)), Revision: c.Revision, Calls: c.Calls, P50: millis(c.P50),
		}
		if err := enc.Encode(line); err != nil {
			return CallsSummary{}, fmt.Errorf("export: 호출 줄 쓰기: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return CallsSummary{}, fmt.Errorf("export: 쓰기: %w", err)
	}
	return sum, nil
}

// WriteCallsFile은 WriteFile과 같은 방법으로 쓴다.
func WriteCallsFile(ctx context.Context, path string, s *sketch.Store, o Options) (sum CallsSummary, err error) {
	err = writeFile(path, o.Mode, func(w io.Writer) error {
		sum, err = WriteCalls(ctx, w, s, o)
		return err
	})
	if err != nil {
		return CallsSummary{}, err
	}
	return sum, nil
}
