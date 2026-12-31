package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-workkit/ops-board/internal/backend"
)

// ErrUnsupported는 거슬러 읽는 길이를 알 수 없는 식이다. `@`로 시각을 고정했거나 기간을 식으로 적었다.
var ErrUnsupported = errors.New("metrics: @로 시각을 고정했거나 기간을 계산하는 식")

// Parsed는 식이 읽는 지표다.
type Parsed struct {
	Selectors []string      // 범위와 offset을 뺀 선택자. 중복 없음
	Lookback  time.Duration // 범위와 offset을 더해 가장 멀리 거슬러 읽는 길이
}

// node는 /api/v1/parse_query의 구문 트리에서 쓰는 값만 담는다. 시간은 밀리초다.
type node struct {
	Type     string `json:"type"`
	Matchers []struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"matchers"`
	Range      int64   `json:"range"`
	Offset     int64   `json:"offset"`
	RangeExpr  *node   `json:"rangeExpr"`
	OffsetExpr *node   `json:"offsetExpr"`
	Timestamp  *int64  `json:"timestamp"`
	StartOrEnd *string `json:"startOrEnd"`
	Expr       *node   `json:"expr"`
	LHS        *node   `json:"lhs"`
	RHS        *node   `json:"rhs"`
	Param      *node   `json:"param"`
	Args       []*node `json:"args"`
}

// Parse는 식의 구문 해석을 Prometheus에 맡긴다. 이 경로는 Prometheus 3부터 있고 실험 기능이다.
func (p *Prometheus) Parse(ctx context.Context, expr string) (Parsed, error) {
	body, err := p.client.Get(ctx, url.Values{"query": {expr}}, "api", "v1", "parse_query")
	if err != nil {
		return Parsed{}, err
	}
	var res struct {
		Status string `json:"status"`
		Data   *node  `json:"data"`
	}
	if json.Unmarshal(body, &res) != nil || res.Status != "success" || res.Data == nil || res.Data.Type == "" {
		return Parsed{}, &backend.Error{Reason: backend.ReasonBadResponse}
	}
	var out Parsed
	if err := out.add(res.Data, 0); err != nil {
		return Parsed{}, err
	}
	return out, nil
}

func (p *Parsed) add(n *node, back time.Duration) error {
	if n == nil {
		return nil
	}
	if n.Timestamp != nil || n.StartOrEnd != nil || n.RangeExpr != nil || n.OffsetExpr != nil {
		return ErrUnsupported
	}
	back += time.Duration(n.Range+n.Offset) * time.Millisecond
	if len(n.Matchers) > 0 {
		p.Lookback = max(p.Lookback, back)
		parts := make([]string, len(n.Matchers))
		for i, m := range n.Matchers {
			parts[i] = strconv.Quote(m.Name) + m.Type + strconv.Quote(m.Value)
		}
		if s := "{" + strings.Join(parts, ",") + "}"; !slices.Contains(p.Selectors, s) {
			p.Selectors = append(p.Selectors, s)
		}
	}
	for _, child := range append([]*node{n.Expr, n.LHS, n.RHS, n.Param}, n.Args...) {
		if err := p.add(child, back); err != nil {
			return err
		}
	}
	return nil
}
