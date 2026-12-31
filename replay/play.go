package replay

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ai-workkit/ops-board/metrics"
)

// maxPoints는 Prometheus가 범위 조회 한 번에 시계열마다 돌려주는 점의 상한이다.
const maxPoints = 11000

// Engine은 *metrics.Prometheus가 만족한다.
type Engine interface {
	Range(ctx context.Context, expr string, from, to time.Time, step time.Duration) ([]metrics.Series, error)
	Parse(ctx context.Context, expr string) (metrics.Parsed, error)
}

// ring은 시계열 하나가 울리기 시작해 멈출 때까지다. 양 끝은 울린 평가 시각이다.
type ring struct {
	labels   map[string]string
	from, to time.Time
}

// played는 규칙 하나를 재생한 결과다. 평가 시각은 begin부터 rule.Interval마다다.
type played struct {
	rule      Rule
	begin     time.Time
	lead      time.Duration // 어느 시각의 판정에 필요한 앞쪽 지표의 길이
	rings     []ring
	selectors []string
	seen      [][]bool // 선택자마다 평가 시각에 지표가 있었는지
}

// play는 [from, to]의 울림을 다시 만든다. 앞쪽 지표가 모자라지 않게 lead보다 먼저 시작한다.
func play(ctx context.Context, e Engine, r Rule, from, to time.Time) (played, error) {
	parsed, err := e.Parse(ctx, r.Expr)
	if err != nil {
		return played{}, err
	}
	p := played{rule: r, lead: parsed.Lookback + r.For, selectors: parsed.Selectors}
	p.begin = from.Add(-r.Interval * (steps(p.lead, r.Interval) + 1))
	n := int(to.Sub(p.begin)/r.Interval) + 1

	// group은 값을 1로 바꾼다. 무한대인 값도 울림이라 값은 읽지 않는다. 줄을 바꿔 식 끝의 주석이 괄호를 막지 않게 한다.
	firing, err := p.query(ctx, e, "group without () (\n"+r.Expr+"\n)", n)
	if err != nil {
		return played{}, err
	}
	for _, key := range slices.Sorted(maps.Keys(firing)) {
		t := firing[key]
		p.rings = append(p.rings, p.hold(t, from)...)
	}
	for _, s := range p.selectors {
		found, err := p.query(ctx, e, "count("+s+")", n)
		if err != nil {
			return played{}, err
		}
		seen := make([]bool, n)
		for _, t := range found {
			seen = t.on
		}
		p.seen = append(p.seen, seen)
	}
	return p, nil
}

// steps는 d를 덮는 평가 간격의 수다.
func steps(d, interval time.Duration) time.Duration { return (d + interval - 1) / interval }

type track struct {
	labels map[string]string
	on     []bool // 평가 시각마다 식의 결과에 있었는지
}

func (p played) at(i int) time.Time { return p.begin.Add(time.Duration(i) * p.rule.Interval) }

// query는 점 수 상한에 맞춰 나눠 읽고 라벨이 같은 시계열을 잇는다.
func (p played) query(ctx context.Context, e Engine, expr string, n int) (map[string]track, error) {
	out := map[string]track{}
	for first := 0; first < n; first += maxPoints {
		series, err := e.Range(ctx, expr, p.at(first), p.at(min(first+maxPoints, n)-1), p.rule.Interval)
		if err != nil {
			return nil, err
		}
		for _, s := range series {
			key := metrics.Selector{Labels: s.Labels}.String()
			t, ok := out[key]
			if !ok {
				t = track{labels: s.Labels, on: make([]bool, n)}
				out[key] = t
			}
			for _, point := range s.Points {
				i := int(point.At.Sub(p.begin) / p.rule.Interval)
				if i < 0 || i >= n || !p.at(i).Equal(point.At) {
					return nil, fmt.Errorf("replay: 묻지 않은 시각의 값: %s", point.At.Format(time.RFC3339))
				}
				t.on[i] = true
			}
		}
	}
	return out, nil
}

// hold는 식이 for 동안 이어진 뒤부터를 울림으로 묶는다. from 전에 끝난 것은 뺀다.
func (p played) hold(t track, from time.Time) []ring {
	labels := maps.Clone(t.labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, p.rule.Labels) // 규칙의 라벨이 시계열의 라벨을 덮는다
	var out []ring
	need := int(steps(p.rule.For, p.rule.Interval))
	run := 0
	for i, on := range t.on {
		if !on {
			run = 0
			continue
		}
		run++
		switch {
		case run == need+1:
			out = append(out, ring{labels: labels, from: p.at(i), to: p.at(i)})
		case run > need+1:
			out[len(out)-1].to = p.at(i)
		}
	}
	return slices.DeleteFunc(out, func(r ring) bool { return r.to.Before(from) })
}

// steady는 [from, to)의 모든 평가 시각에 지표가 하나라도 있었는지다. 오류 지표처럼 평소에 없는 것이 있어 하나만 본다.
func (p played) steady(from, to time.Time) bool {
	return p.every(from, to, func(i int) bool {
		return slices.ContainsFunc(p.seen, func(seen []bool) bool { return seen[i] })
	})
}

// complete는 [from, to)의 모든 평가 시각에 식의 지표가 모두 있었는지다.
func (p played) complete(from, to time.Time) bool {
	return p.every(from, to, func(i int) bool {
		return !slices.ContainsFunc(p.seen, func(seen []bool) bool { return !seen[i] })
	})
}

func (p played) every(from, to time.Time, ok func(int) bool) bool {
	checked := false
	for i := int(steps(from.Sub(p.begin), p.rule.Interval)); p.at(i).Before(to); i++ {
		if !ok(i) {
			return false
		}
		checked = true
	}
	return checked
}
