package card

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ai-workkit/ops-board/metrics"
	"github.com/ai-workkit/ops-board/rules"
)

const compareSchema = "ops-board.deploy_compare.v1"

// ErrUnknownDeploy는 규칙에 없는 배포이거나 그 배포의 것이 아닌 ReplicaSet이다.
var ErrUnknownDeploy = errors.New("card: 없는 배포")

// Unknown은 조회는 됐지만 비율을 말할 수 없는 창이다.
const Unknown Status = "unknown"

// Unknown의 Reason이다.
const (
	reasonTooEarly    = "too_early"      // 배포 뒤 창이 아직 닫히지 않음
	reasonNoData      = "no_data"        // 전체 요청의 시계열이 없음
	reasonFewRequests = "few_requests"   // 요청이 min_requests보다 적음
	reasonNoGood      = "no_good_series" // good의 시계열이 없어 나쁜 요청 수를 모름
)

// DeployChoice는 비교할 배포다. ReplicaSet이 비면 고를 수 있는 배포의 목록만 낸다.
type DeployChoice struct {
	Namespace, Deployment, ReplicaSet string
	Window                            time.Duration // 초 단위
}

// DeployCompare는 배포의 목록과 고른 배포의 앞뒤다. 좋아졌는지는 판정하지 않는다.
type DeployCompare struct {
	Schema     string         `json:"schema"`
	Namespace  string         `json:"namespace"`
	Deployment string         `json:"deployment"`
	BuiltAt    string         `json:"built_at"`
	Deploys    []ReplicaSet   `json:"deploys"` // 최근순
	Note       string         `json:"note"`
	Compare    *DeployWindows `json:"compare,omitempty"`
}

// DeployWindows는 ReplicaSet이 생긴 시각의 앞뒤 같은 길이의 창이다.
type DeployWindows struct {
	ReplicaSet  ReplicaSet   `json:"replicaset"`
	Window      string       `json:"window"`
	MinRequests int64        `json:"min_requests"`
	Others      []ReplicaSet `json:"other_deploys,omitempty"` // 두 창에 든 같은 배포의 다른 ReplicaSet
	SLOs        []SLOWindows `json:"slos"`
}

// SLOWindows는 SLO 하나의 앞뒤다.
type SLOWindows struct {
	SLO     string `json:"slo"`
	Service string `json:"service"`
	Before  Window `json:"before"`
	After   Window `json:"after"`
}

// Window는 창 하나의 값이다. ok가 아니면 BadRatio는 null이다.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
	State
	Requests *int64   `json:"requests"`
	BadRatio *float64 `json:"bad_ratio"`
}

// CompareDeploy는 배포의 목록을 읽고, 고른 ReplicaSet이 생긴 시각의 앞뒤를 SLO마다 나란히 낸다.
// 목록을 읽지 못하면 오류이고, 창의 조회 실패는 그 창에 남긴다.
func CompareDeploy(ctx context.Context, q metrics.Querier, rule rules.Card, burn rules.Burn, c DeployChoice, now time.Time) (DeployCompare, error) {
	out := DeployCompare{Schema: compareSchema, Namespace: c.Namespace, Deployment: c.Deployment, BuiltAt: stamp(now),
		Deploys: []ReplicaSet{}, Note: noteRollback}
	target := rules.CardTarget{Namespace: c.Namespace, Deployment: c.Deployment}
	var slos []rules.SLO
	for _, t := range rule.Targets {
		if t.Namespace != c.Namespace || t.Deployment != c.Deployment {
			continue
		}
		i := slices.IndexFunc(burn.SLOs, func(s rules.SLO) bool { return s.ID == t.SLO })
		if i < 0 {
			return out, fmt.Errorf("%w: 번레이트 규칙에 %s가 없음", ErrUnknownDeploy, t.SLO)
		}
		slos = append(slos, burn.SLOs[i])
	}
	if len(slos) == 0 {
		return out, fmt.Errorf("%w: 카드 규칙에 %s/%s가 없음", ErrUnknownDeploy, c.Namespace, c.Deployment)
	}
	all, err := created(ctx, q, target, time.Time{}, now)
	if err != nil {
		return out, fmt.Errorf("card: 배포 목록: %w", err)
	}
	out.Deploys = append(out.Deploys, all[:min(len(all), maxDeploys)]...)
	if c.ReplicaSet == "" {
		return out, nil
	}
	i := slices.IndexFunc(all, func(r ReplicaSet) bool { return r.Name == c.ReplicaSet })
	if i < 0 {
		return out, fmt.Errorf("%w: %s/%s의 ReplicaSet %s", ErrUnknownDeploy, c.Namespace, c.Deployment, c.ReplicaSet)
	}

	at := all[i].at
	from, to := at.Add(-c.Window), at.Add(c.Window)
	w := DeployWindows{ReplicaSet: all[i], Window: c.Window.String(), MinRequests: burn.MinRequests}
	for _, r := range all {
		if r.Name != c.ReplicaSet && !r.at.Before(from) && !r.at.After(to) {
			w.Others = append(w.Others, r)
		}
	}
	for _, s := range slos {
		w.SLOs = append(w.SLOs, SLOWindows{SLO: s.ID, Service: s.Service,
			Before: readWindow(ctx, q, s, burn.MinRequests, from, at, now),
			After:  readWindow(ctx, q, s, burn.MinRequests, at, to, now)})
	}
	out.Compare = &w
	return out, nil
}

func readWindow(ctx context.Context, q metrics.Querier, s rules.SLO, minRequests int64, from, to, now time.Time) Window {
	out := Window{From: stamp(from), To: stamp(to), State: State{Status: Unknown}}
	if to.After(now) {
		out.Reason = reasonTooEarly
		return out
	}
	r, err := windowRatio(ctx, q, s, to.Sub(from), to)
	if err != nil {
		out.State = failure(err)
		return out
	}
	if r == nil {
		out.Reason = reasonNoData
		return out
	}
	out.Requests = &r.Requests
	switch {
	case r.Requests < minRequests:
		out.Reason = reasonFewRequests
	case r.BadRatio == nil:
		out.Reason = reasonNoGood
	default:
		out.Status, out.BadRatio = OK, r.BadRatio
	}
	return out
}
