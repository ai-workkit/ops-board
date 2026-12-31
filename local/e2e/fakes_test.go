//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ai-workkit/bot-record/record"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

const githubLogin = "example-bot"

type label struct {
	Name string `json:"name"`
}

type issue struct {
	Number int               `json:"number"`
	Title  string            `json:"title"`
	Body   string            `json:"body"`
	User   map[string]string `json:"user"`
	Labels []label           `json:"labels"`
}

// github는 이슈를 만들고 목록을 주는 가짜 GitHub다. 토큰이 틀리면 거부한다.
type github struct {
	token  string
	mu     sync.Mutex
	issues []issue
}

func (g *github) all() []issue {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.issues)
}

func (g *github) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := "/repos/" + repo + "/issues"
	if r.Header.Get("Authorization") != "Bearer "+g.token || r.URL.Path != path {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	status, answer := http.StatusOK, any(g.issues)
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("page") != "1" || g.issues == nil {
			answer = []issue{}
		}
	case http.MethodPost:
		var in struct {
			Title, Body string
			Labels      []string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, `{"message":"Problems parsing JSON"}`, http.StatusBadRequest)
			return
		}
		made := issue{Number: len(g.issues) + 1, Title: in.Title, Body: in.Body, User: map[string]string{"login": githubLogin}, Labels: []label{}}
		for _, name := range in.Labels {
			made.Labels = append(made.Labels, label{name})
		}
		g.issues = append(g.issues, made)
		status, answer = http.StatusCreated, made
	default:
		status, answer = http.StatusMethodNotAllowed, map[string]string{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(answer)
}

// spans는 게이트가 보낸 span을 record.Run으로 되돌려 모으는 가짜 OTLP 수집기다.
type spans struct {
	mu   sync.Mutex
	runs []record.Run
}

func (s *spans) all() []record.Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.runs)
}

func (s *spans) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var in collector.ExportTraceServiceRequest
	if err == nil {
		err = proto.Unmarshal(body, &in)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, resource := range in.GetResourceSpans() {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				run := record.Run{Attrs: record.Span{}, Start: time.Unix(0, int64(span.GetStartTimeUnixNano())).UTC(),
					End: time.Unix(0, int64(span.GetEndTimeUnixNano())).UTC()}
				for _, a := range span.GetAttributes() {
					if strings.HasPrefix(a.GetKey(), "bot.") {
						run.Attrs[a.GetKey()] = value(a.GetValue())
					}
				}
				s.runs = append(s.runs, run)
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func value(v *common.AnyValue) any {
	switch v := v.GetValue().(type) {
	case *common.AnyValue_StringValue:
		return v.StringValue
	case *common.AnyValue_IntValue:
		return v.IntValue
	case *common.AnyValue_BoolValue:
		return v.BoolValue
	case *common.AnyValue_DoubleValue:
		return v.DoubleValue
	}
	return nil
}
