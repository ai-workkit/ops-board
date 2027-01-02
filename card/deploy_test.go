package card

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/metrics"
)

// deployed는 가짜의 demo-shop-new가 생긴 시각이다.
var deployed = fired.Add(-time.Hour)

// windowed는 demo-shop-new의 앞뒤 창에 다른 값을 낸다. 배포 목록은 fake의 것이다.
type windowed struct {
	metrics.Querier
	before, after map[string]float64 // 지표 이름의 일부 → 값. 없으면 시계열이 없다
	fail          string             // 이 글이 든 식의 뒤 창 조회만 실패
	asked         []string           // 창 조회의 길이와 끝 시각
}

func (w *windowed) Instant(ctx context.Context, expr string, at time.Time) ([]metrics.Series, error) {
	if !strings.HasPrefix(expr, "sum(increase(") {
		return w.Querier.Instant(ctx, expr, at)
	}
	w.asked = append(w.asked, expr[strings.LastIndex(expr, "["):]+" "+stamp(at))
	values := w.before
	if at.After(deployed) {
		values = w.after
		if w.fail != "" && strings.Contains(expr, w.fail) {
			return nil, errors.New("모양이 다름")
		}
	}
	name := "calls"
	switch {
	case strings.Contains(expr, "_bucket"):
		name = "good"
	case strings.Contains(expr, "status_code="):
		name = "errors"
	case strings.Contains(expr, "_count"):
		name = "count"
	}
	v, ok := values[name]
	if !ok {
		return nil, nil
	}
	return []metrics.Series{{Points: []metrics.Point{{At: at, Value: v}}}}, nil
}

func newWindowed(t *testing.T, f *fake) *windowed {
	return &windowed{Querier: sources(t, f).Metrics,
		before: map[string]float64{"count": 1000, "good": 990, "calls": 1000},
		after:  map[string]float64{"count": 400, "good": 300, "calls": 400, "errors": 4}}
}

func compareNew(t *testing.T, w *windowed, at time.Time) DeployCompare {
	t.Helper()
	rule, burn := repoRules(t)
	got, err := CompareDeploy(t.Context(), w, rule, burn,
		DeployChoice{Namespace: "demo", Deployment: "demo-shop", ReplicaSet: "demo-shop-new", Window: time.Hour}, at)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDeployCompareShowsBothWindows(t *testing.T) {
	w := newWindowed(t, newFake())
	got := asJSON(t, compareNew(t, w, now))
	want := `{"schema":"ops-board.deploy_compare.v1","namespace":"demo","deployment":"demo-shop","built_at":"2026-12-22T04:06:20Z",` +
		`"deploys":[{"name":"demo-shop-new","created_at":"2026-12-22T03:06:00Z"},{"name":"demo-shop-old","created_at":"2026-12-20T04:06:00Z"}],` +
		`"note":"rollback_not_shown","compare":{"replicaset":{"name":"demo-shop-new","created_at":"2026-12-22T03:06:00Z"},"window":"1h0m0s","min_requests":100,"slos":[` +
		`{"slo":"demo-shop-latency","service":"demo-shop",` +
		`"before":{"from":"2026-12-22T02:06:00Z","to":"2026-12-22T03:06:00Z","status":"ok","requests":1000,"bad_ratio":0.01},` +
		`"after":{"from":"2026-12-22T03:06:00Z","to":"2026-12-22T04:06:00Z","status":"ok","requests":400,"bad_ratio":0.25}},` +
		`{"slo":"demo-shop-errors","service":"demo-shop",` +
		`"before":{"from":"2026-12-22T02:06:00Z","to":"2026-12-22T03:06:00Z","status":"ok","requests":1000,"bad_ratio":0},` +
		`"after":{"from":"2026-12-22T03:06:00Z","to":"2026-12-22T04:06:00Z","status":"ok","requests":400,"bad_ratio":0.01}}]}}`
	if got != want {
		t.Errorf("얻음\n%s\n기대값\n%s", got, want)
	}
	for _, q := range w.asked {
		if q != "[3600s])) 2026-12-22T03:06:00Z" && q != "[3600s])) 2026-12-22T04:06:00Z" {
			t.Errorf("앞뒤 창이 아닌 조회 %s", q)
		}
	}
}

// 표본이 모자라거나 창이 닫히지 않으면 비율을 내지 않는다.
func TestDeployCompareUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		after map[string]float64
		at    time.Time
		want  string
	}{
		"하한보다 하나 적음":   {map[string]float64{"count": 99, "good": 0}, now, `"status":"unknown","reason":"few_requests","requests":99,"bad_ratio":null`},
		"하한과 같음":       {map[string]float64{"count": 100, "good": 50}, now, `"status":"ok","requests":100,"bad_ratio":0.5`},
		"요청 0건":        {map[string]float64{"count": 0, "good": 0}, now, `"status":"unknown","reason":"few_requests","requests":0,"bad_ratio":null`},
		"시계열 없음":       {nil, now, `"status":"unknown","reason":"no_data","requests":null,"bad_ratio":null`},
		"good의 시계열 없음": {map[string]float64{"count": 400}, now, `"status":"unknown","reason":"no_good_series","requests":400,"bad_ratio":null`},
		"창이 1초 모자람":    {map[string]float64{"count": 400, "good": 400}, deployed.Add(time.Hour - time.Second), `"status":"unknown","reason":"too_early","requests":null,"bad_ratio":null`},
		"창이 막 닫힘":      {map[string]float64{"count": 400, "good": 400}, deployed.Add(time.Hour), `"status":"ok","requests":400,"bad_ratio":0`},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWindowed(t, newFake())
			w.after = c.after
			slo := compareNew(t, w, c.at).Compare.SLOs[0]
			if got := asJSON(t, slo.After); !strings.Contains(got, c.want+"}") {
				t.Errorf("얻음 %s, 기대값 %s", got, c.want)
			}
			if slo.Before.Status != OK || *slo.Before.Requests != 1000 {
				t.Errorf("앞 창 %s", asJSON(t, slo.Before))
			}
		})
	}
}

// 한 조회의 실패는 그 창에만 남는다.
func TestDeployCompareFailedWindow(t *testing.T) {
	w := newWindowed(t, newFake())
	w.fail = "_bucket"
	c := compareNew(t, w, now).Compare
	if got := asJSON(t, c.SLOs[0].After); !strings.Contains(got, `"status":"failed","reason":"bad_response","requests":null,"bad_ratio":null`) {
		t.Error(got)
	}
	if c.SLOs[0].Before.Status != OK || c.SLOs[1].Before.Status != OK || c.SLOs[1].After.Status != OK {
		t.Error(asJSON(t, c))
	}
}

// 앞뒤 창에 든 같은 배포의 다른 ReplicaSet을 알린다. 창 밖의 것과 다른 배포의 것은 아니다.
func TestDeployCompareOtherDeploys(t *testing.T) {
	f := newFake()
	f.replicaSets = append(f.replicaSets,
		replicaSet{"first", "demo-shop", deployed.Add(-time.Hour)},
		replicaSet{"early", "demo-shop", deployed.Add(-time.Hour - time.Second)},
		replicaSet{"last", "demo-shop", deployed.Add(time.Hour)},
		replicaSet{"elsewhere", "demo-shop-worker", deployed})
	got := asJSON(t, compareNew(t, newWindowed(t, f), now).Compare.Others)
	if want := `[{"name":"last","created_at":"2026-12-22T04:06:00Z"},{"name":"first","created_at":"2026-12-22T02:06:00Z"}]`; got != want {
		t.Errorf("얻음 %s, 기대값 %s", got, want)
	}
}

func TestDeployCompareChoice(t *testing.T) {
	rule, burn := repoRules(t)
	ask := func(f *fake, c DeployChoice) (DeployCompare, error) {
		c.Namespace, c.Window = "demo", time.Hour
		return CompareDeploy(t.Context(), newWindowed(t, f), rule, burn, c, now)
	}
	// 고르지 않으면 목록만 낸다.
	got, err := ask(newFake(), DeployChoice{Deployment: "demo-shop"})
	if err != nil || len(got.Deploys) != 2 || got.Compare != nil {
		t.Errorf("%+v %v", got, err)
	}
	empty := newFake()
	empty.noData = true
	if got, err := ask(empty, DeployChoice{Deployment: "demo-shop"}); err != nil || !strings.Contains(asJSON(t, got), `"deploys":[],`) {
		t.Errorf("%+v %v", got, err)
	}
	for _, c := range []DeployChoice{
		{Deployment: "demo-shop-worker"}, // 규칙에 없는 배포
		{Deployment: "demo-shop", ReplicaSet: "demo-shop-worker-1"},
	} {
		if _, err := ask(newFake(), c); !errors.Is(err, ErrUnknownDeploy) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	failing := newFake()
	failing.fail = "kube_replicaset_created"
	if _, err := ask(failing, DeployChoice{Deployment: "demo-shop"}); err == nil || errors.Is(err, ErrUnknownDeploy) {
		t.Errorf("목록 조회 실패: %v", err)
	}
	// 규칙 두 파일이 어긋나면 빈 비교를 내지 않는다.
	burn.SLOs = burn.SLOs[:1]
	if _, err := ask(newFake(), DeployChoice{Deployment: "demo-shop"}); !errors.Is(err, ErrUnknownDeploy) {
		t.Errorf("burn에 없는 SLO: %v", err)
	}
}

// 오래된 배포도 고를 수 있게 목록 밖의 ReplicaSet도 받는다.
func TestDeployCompareBeyondList(t *testing.T) {
	f := newFake()
	for i := range maxDeploys {
		f.replicaSets = append(f.replicaSets, replicaSet{"newer-" + string(rune('a'+i)), "demo-shop", now.Add(-time.Duration(i) * time.Second)})
	}
	got := compareNew(t, newWindowed(t, f), now)
	if len(got.Deploys) != maxDeploys || got.Compare.ReplicaSet.Name != "demo-shop-new" {
		t.Errorf("%s", asJSON(t, got))
	}
}
