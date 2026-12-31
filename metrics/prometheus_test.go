package metrics

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/internal/backend"
)

func prometheus(t *testing.T, handler http.HandlerFunc) *Prometheus {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := NewPrometheus(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

var at = time.Date(2026, 12, 22, 4, 6, 0, 500e6, time.UTC)

func TestInstant(t *testing.T) {
	var got string
	p := prometheus(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path + " " + r.URL.Query().Get("query") + " " + r.URL.Query().Get("time")
		respond(`{"status":"success","infos":["x"],"data":{"resultType":"vector","result":[{"metric":{"a":"b"},"value":[1797912360,"1303.5"]}]}}`)(w, r)
	})
	series, err := p.Instant(t.Context(), "up", at)
	if err != nil {
		t.Fatal(err)
	}
	if got != "/api/v1/query up 1797912360" || len(series) != 1 || series[0].Labels["a"] != "b" ||
		len(series[0].Points) != 1 || series[0].Points[0].Value != 1303.5 || series[0].Points[0].At.Unix() != 1797912360 {
		t.Fatalf("%s %+v", got, series)
	}
	empty, err := prometheus(t, respond(`{"status":"success","data":{"resultType":"vector","result":[]}}`)).Instant(t.Context(), "up", at)
	if err != nil || len(empty) != 0 {
		t.Fatal(empty, err)
	}
}

func TestRange(t *testing.T) {
	var got string
	p := prometheus(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		got = r.URL.Path + " " + q.Get("query") + " " + q.Get("start") + " " + q.Get("end") + " " + q.Get("step")
		respond(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1797912000,"1"],[1797912300,"2.5"]]}]}}`)(w, r)
	})
	series, err := p.Range(t.Context(), "up", at.Add(-time.Hour), at, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got != "/api/v1/query_range up 1797908760 1797912360 300" || len(series) != 1 || len(series[0].Points) != 2 ||
		series[0].Points[1].Value != 2.5 || series[0].Points[1].At.Unix() != 1797912300 {
		t.Fatalf("%s %+v", got, series)
	}
	for name, body := range map[string]string{
		"warnings":          `{"status":"success","warnings":["partial"],"data":{"resultType":"matrix","result":[]}}`,
		"wrong_result_type": `{"status":"success","data":{"resultType":"vector","result":[]}}`,
		"inf":               `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1,"1"],[2,"+Inf"]]}]}}`,
	} {
		_, err := prometheus(t, respond(body)).Range(t.Context(), "up", at, at, time.Minute)
		var be *backend.Error
		if !errors.As(err, &be) || be.Reason != "bad_response" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestPrometheusRejects(t *testing.T) {
	vector := func(value string) string {
		return `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":` + value + `}]}}`
	}
	for name, body := range map[string]string{
		"warnings":          `{"status":"success","warnings":["partial"],"data":{"resultType":"vector","result":[]}}`,
		"nan":               vector(`[1,"NaN"]`),
		"inf":               vector(`[1,"+Inf"]`),
		"not_number":        vector(`[1,"x"]`),
		"short_value":       vector(`[1]`),
		"wrong_result_type": `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		"status_error":      `{"status":"error","data":{"resultType":"vector","result":[]}}`,
		"no_result":         `{"status":"success","data":{"resultType":"vector"}}`,
		"not_json":          "no",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := prometheus(t, respond(body)).Instant(t.Context(), "up", at)
			var be *backend.Error
			if !errors.As(err, &be) || be.Reason != "bad_response" {
				t.Fatalf("err = %v", err)
			}
		})
	}
	_, err := prometheus(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}).Instant(t.Context(), "up", at)
	if !errors.Is(err, backend.ErrBackend) {
		t.Errorf("err = %v", err)
	}
}

func TestSelectorEscapesValues(t *testing.T) {
	s := Selector{Metric: "m_total", Labels: map[string]string{"b": "x\"} or up{a=\"", "a": "1\\\n2"}}
	want := `m_total{a="1\\\n2",b="x\"} or up{a=\""}`
	if got := s.String(); got != want {
		t.Errorf("got %s", got)
	}
}

func TestIncrease(t *testing.T) {
	s := Selector{Metric: "m", Labels: map[string]string{"service_name": "a", "le": "1000.0"}}
	if got, want := Increase(s, time.Hour), `sum(increase(m{le="1000.0",service_name="a"}[3600s]))`; got != want {
		t.Errorf("got %s", got)
	}
	if got, want := IncreaseOffset(Selector{Metric: "m"}, time.Hour, 168*time.Hour), `sum(increase(m[3600s] offset 604800s))`; got != want {
		t.Errorf("got %s", got)
	}
}

// Prometheus 3.17.0이 아래 식에 낸 응답이다.
// sum by (service) (rate(shop_errors_total{service=~"o.*",x!="q\"z"}[2m] offset 1h))
// / ignoring(a) max_over_time(topk(3, up{job="x"})[10m:1m] offset -5m) > bool 0.05
const parsedQuery = `{"status":"success","data":{"bool":true,"lhs":{"bool":false,"lhs":{"expr":{"args":[{"anchored":false,"matchers":[{"name":"service","type":"=~","value":"o.*"},{"name":"x","type":"!=","value":"q\"z"},{"name":"__name__","type":"=","value":"shop_errors_total"}],"name":"shop_errors_total","offset":3600000,"offsetExpr":null,"range":120000,"rangeExpr":null,"smoothed":false,"startOrEnd":null,"timestamp":null,"type":"matrixSelector"}],"func":{"argTypes":["matrix"],"name":"rate","returnType":"vector","variadic":0},"type":"call"},"grouping":["service"],"op":"sum","param":null,"type":"aggregation","without":false},"matching":{"card":"one-to-one","fillValues":{"lhs":null,"rhs":null},"include":[],"labels":["a"],"on":false},"op":"/","rhs":{"args":[{"expr":{"expr":{"anchored":false,"matchers":[{"name":"job","type":"=","value":"x"},{"name":"__name__","type":"=","value":"up"}],"name":"up","offset":0,"offsetExpr":null,"smoothed":false,"startOrEnd":null,"timestamp":null,"type":"vectorSelector"},"grouping":[],"op":"topk","param":{"type":"numberLiteral","val":"3"},"type":"aggregation","without":false},"offset":-300000,"offsetExpr":null,"range":600000,"rangeExpr":null,"startOrEnd":null,"step":60000,"stepExpr":null,"timestamp":null,"type":"subquery"}],"func":{"argTypes":["matrix"],"name":"max_over_time","returnType":"vector","variadic":0},"type":"call"},"type":"binaryExpr"},"matching":null,"op":"\u003e","rhs":{"type":"numberLiteral","val":"0.05"},"type":"binaryExpr"}}`

func TestParse(t *testing.T) {
	var got string
	p := prometheus(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path + " " + r.URL.Query().Get("query")
		respond(parsedQuery)(w, r)
	})
	parsed, err := p.Parse(t.Context(), "x > 1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`{"service"=~"o.*","x"!="q\"z","__name__"="shop_errors_total"}`, `{"job"="x","__name__"="up"}`}
	if got != "/api/v1/parse_query x > 1" || !slices.Equal(parsed.Selectors, want) || parsed.Lookback != 62*time.Minute {
		t.Errorf("%s %+v", got, parsed)
	}
}

// 같은 지표를 두 번 쓰는 식은 한 번만 확인한다.
func TestParseSameSelector(t *testing.T) {
	const up = `{"type":"vectorSelector","matchers":[{"name":"__name__","type":"=","value":"up"}]}`
	p := prometheus(t, respond(`{"status":"success","data":{"type":"binaryExpr","lhs":`+up+`,"rhs":`+up+`}}`))
	if parsed, err := p.Parse(t.Context(), "up == up"); err != nil || len(parsed.Selectors) != 1 {
		t.Errorf("%+v %v", parsed, err)
	}
}

func TestParseRejects(t *testing.T) {
	change := func(old, now string) string {
		out := strings.Replace(parsedQuery, old, now, 1)
		if out == parsedQuery {
			t.Fatalf("%q가 없음", old)
		}
		return out
	}
	for name, c := range map[string]struct {
		body string
		want error
	}{
		"at_time":       {change(`"timestamp":null`, `"timestamp":100000`), ErrUnsupported},
		"at_end":        {change(`"startOrEnd":null`, `"startOrEnd":"end"`), ErrUnsupported},
		"range_expr":    {change(`"rangeExpr":null`, `"rangeExpr":{"type":"durationExpr"}`), ErrUnsupported},
		"offset_expr":   {change(`"offsetExpr":null`, `"offsetExpr":{"type":"durationExpr"}`), ErrUnsupported},
		"subquery_expr": {change(`"rangeExpr":null,"startOrEnd":null,"step"`, `"rangeExpr":{},"startOrEnd":null,"step"`), ErrUnsupported},
		"error":         {`{"status":"error","data":{"type":"vectorSelector"}}`, backend.ErrBackend},
		"no_data":       {`{"status":"success"}`, backend.ErrBackend},
		"no_type":       {`{"status":"success","data":{}}`, backend.ErrBackend},
		"not_json":      {`<html>`, backend.ErrBackend},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := prometheus(t, respond(c.body)).Parse(t.Context(), "up"); !errors.Is(err, c.want) {
				t.Errorf("%+v %v", got, err)
			}
		})
	}
}
