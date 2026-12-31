package replay

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"
)

// Verdict는 장애 하나에서 새 규칙이 옛 규칙과 어떻게 다른지다.
type Verdict string

const (
	Missed     Verdict = "missed"      // 옛 규칙은 울렸고 새 규칙은 안 울림
	Late       Verdict = "late"        // 둘 다 울렸고 새 규칙이 늦음
	Same       Verdict = "same"        // 같은 때 울림
	Earlier    Verdict = "earlier"     // 새 규칙이 먼저 울림
	Caught     Verdict = "caught"      // 새 규칙만 울림
	MissedBoth Verdict = "missed_both" // 둘 다 안 울림
	Undecided  Verdict = "undecided"   // 확인 못 함
)

// 확인하지 못한 이유다.
const (
	ReasonNoTime     = "no_time"      // 장애의 시작이나 끝이 없음
	ReasonOutOfRange = "out_of_range" // 장애가 재생 기간 밖에 걸침
	ReasonTooShort   = "too_short"    // 장애가 평가 간격보다 짧아 평가 시각이 없음
	ReasonNoData     = "no_data"      // 판정에 필요한 앞쪽 지표가 없음. 보관 기간이 지났거나 수집이 끊김
	ReasonPartial    = "partial_data" // 안 울렸지만 식의 지표 일부가 없어 놓쳤다고 할 수 없음
)

// IncidentResult는 장애 하나의 판정이다. 울린 시각은 장애의 시작보다 이르지 않게 적는다.
type IncidentResult struct {
	ID      string     `json:"id"`
	Verdict Verdict    `json:"verdict"`
	Reason  string     `json:"reason,omitempty"`
	Old     *time.Time `json:"old_first_firing"`
	New     *time.Time `json:"new_first_firing"`
	// DelaySeconds는 새 규칙이 늦어진 시간이다. 먼저 울렸으면 음수, 둘 다 울린 장애가 아니면 null이다.
	DelaySeconds *int64 `json:"delay_seconds"`
}

// Rings는 재생 기간에 울린 횟수다. 확인하지 못한 수는 0이 아니라 null이고 이유가 있다.
type Rings struct {
	Total           *int   `json:"total"`
	OutsideIncident *int   `json:"outside_incident"`
	Reason          string `json:"reason,omitempty"`
}

// AlertResult는 경보 이름 하나의 울림이다. Fewer는 줄어든 수이고 늘었으면 음수다.
type AlertResult struct {
	Alert        string `json:"alert"`
	Old          Rings  `json:"old"`
	New          Rings  `json:"new"`
	Fewer        *int   `json:"fewer"`
	FewerOutside *int   `json:"fewer_outside_incident"`
}

// Result는 재생 한 번의 결과다.
type Result struct {
	Incidents []IncidentResult `json:"incidents"`
	Alerts    []AlertResult    `json:"alerts"`
}

// Compare는 Check를 통과한 두 규칙을 [from, to]에 다시 돌린다. from과 to는 초 단위다. 조회가 하나라도 실패하면 결과를 내지 않는다.
func Compare(ctx context.Context, e Engine, before, after RuleFile, incidents []Incident, from, to time.Time) (Result, error) {
	names := slices.Sorted(maps.Keys(before.Alerts))
	for name := range after.Alerts {
		if before.Alerts[name] == nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	res := Result{Incidents: []IncidentResult{}, Alerts: []AlertResult{}}
	old, now := map[string][]played{}, map[string][]played{}
	for _, name := range names {
		var err error
		if old[name], err = playAll(ctx, e, name, before.Alerts[name], from, to); err != nil {
			return Result{}, err
		}
		if reflect.DeepEqual(before.Alerts[name], after.Alerts[name]) {
			now[name] = old[name]
		} else if now[name], err = playAll(ctx, e, name, after.Alerts[name], from, to); err != nil {
			return Result{}, err
		}
		a := AlertResult{Alert: name, Old: count(old[name], name, incidents, from, to), New: count(now[name], name, incidents, from, to)}
		a.Fewer = minus(a.Old.Total, a.New.Total)
		a.FewerOutside = minus(a.Old.OutsideIncident, a.New.OutsideIncident)
		res.Alerts = append(res.Alerts, a)
	}
	for _, i := range incidents {
		res.Incidents = append(res.Incidents, judge(i, old, now, from, to))
	}
	return res, nil
}

func playAll(ctx context.Context, e Engine, name string, rules []Rule, from, to time.Time) ([]played, error) {
	var out []played
	for _, r := range rules {
		p, err := play(ctx, e, r, from, to)
		if err != nil {
			return nil, fmt.Errorf("경보 %q: %w", name, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func minus(a, b *int) *int {
	if a == nil || b == nil {
		return nil
	}
	d := *a - *b
	return &d
}

func judge(i Incident, old, now map[string][]played, from, to time.Time) IncidentResult {
	res := IncidentResult{ID: i.ID, Verdict: Undecided}
	switch {
	case !i.timed():
		res.Reason = ReasonNoTime
		return res
	case i.Start.Before(from) || i.End.After(to):
		res.Reason = ReasonOutOfRange
		return res
	}
	var oldReason, newReason string
	res.Old, oldReason = detect(i, old)
	res.New, newReason = detect(i, now)
	if res.Reason = cmp.Or(oldReason, newReason); res.Reason != "" {
		return res
	}
	switch {
	case res.Old == nil && res.New == nil:
		res.Verdict = MissedBoth
	case res.New == nil:
		res.Verdict = Missed
	case res.Old == nil:
		res.Verdict = Caught
	default:
		delay := int64(res.New.Sub(*res.Old) / time.Second)
		res.DelaySeconds = &delay
		res.Verdict = Same
		if delay > 0 {
			res.Verdict = Late
		} else if delay < 0 {
			res.Verdict = Earlier
		}
	}
	return res
}

// detect는 장애 동안 처음 울린 시각이다. 규칙 하나라도 확인하지 못하면 시각 대신 이유를 낸다.
func detect(i Incident, by map[string][]played) (*time.Time, string) {
	var first *time.Time
	for _, name := range i.Alerts {
		for _, p := range by[name] {
			at, reason := p.detect(i)
			if reason != "" {
				return nil, reason
			}
			if at != nil && (first == nil || at.Before(*first)) {
				first = at
			}
		}
	}
	return first, ""
}

func (p played) detect(i Incident) (*time.Time, string) {
	needed := i.Start.Add(-p.lead - p.rule.Interval)
	if !p.steady(needed, i.Start) {
		return nil, ReasonNoData
	}
	var first *time.Time
	for _, r := range p.rings {
		if !r.during(i) {
			continue
		}
		// 시작 전부터 울리던 것은 시작할 때 이미 알고 있던 것이다.
		at := r.from
		if at.Before(i.Start) {
			at = i.Start
		}
		if first == nil || at.Before(*first) {
			first = &at
		}
	}
	end := i.End.Add(time.Second)
	switch {
	case first != nil:
		return first, ""
	case !p.every(i.Start, end, func(int) bool { return true }):
		return nil, ReasonTooShort
	case !p.complete(needed, end):
		return nil, ReasonPartial
	}
	return nil, ""
}

// during은 장애 동안 울렸고 라벨도 맞는지다.
func (r ring) during(i Incident) bool {
	if r.from.After(i.End) || r.to.Before(i.Start) {
		return false
	}
	for k, v := range i.Labels {
		if r.labels[k] != v {
			return false
		}
	}
	return true
}

// count는 울린 횟수와 그중 장애와 겹치지 않은 횟수다. 시각을 모르는 장애가 있으면 장애 밖인지 알 수 없다.
func count(all []played, name string, incidents []Incident, from, to time.Time) Rings {
	total, outside := 0, 0
	timed := true
	var own []Incident
	for _, i := range incidents {
		if slices.Contains(i.Alerts, name) {
			own = append(own, i)
			timed = timed && i.timed()
		}
	}
	for _, p := range all {
		if !p.steady(p.begin, to.Add(time.Second)) {
			return Rings{Reason: ReasonNoData}
		}
		// 한 번도 없던 지표를 쓰는 규칙은 안 울린 것이 아니라 계산하지 못한 것이다.
		for _, seen := range p.seen {
			if !slices.Contains(seen, true) {
				return Rings{Reason: ReasonPartial}
			}
		}
		total += len(p.rings)
		for _, r := range p.rings {
			if !slices.ContainsFunc(own, r.during) {
				outside++
			}
		}
	}
	if !timed {
		return Rings{Total: &total, Reason: ReasonNoTime}
	}
	return Rings{Total: &total, OutsideIncident: &outside}
}
