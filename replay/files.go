// Package replay는 옛 경보 규칙과 새 경보 규칙을 지난 지표에 다시 돌려 장애 기록과 맞춘다.
// 식은 Prometheus가 계산하고, 이 패키지는 for와 장애 시각의 대조만 한다. 규칙과 경보를 바꾸지 않는다.
package replay

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

const incidentsSchema = "ops-board.incidents.v1"

// ErrBadFile은 재생할 수 없는 규칙 파일이나 장애 기록이다.
var ErrBadFile = errors.New("replay: 파일 오류")

// Rule은 경보 규칙에서 재생에 쓰는 값이다.
type Rule struct {
	Expr          string
	For, Interval time.Duration
	Labels        map[string]string // 그룹과 규칙이 붙이는 라벨
}

// RuleFile은 Prometheus 규칙 파일 하나다. 이름이 같은 경보는 함께 둔다.
type RuleFile struct {
	Version string // 파일 바이트의 SHA-256 앞 16자
	Alerts  map[string][]Rule
	records map[string][]string // 기록 규칙의 식
}

// Incident는 장애 하나다. 시각이 없으면 zero다.
type Incident struct {
	ID         string
	Start, End time.Time
	Alerts     []string          // 이 장애에 울려야 하는 경보
	Labels     map[string]string // 울린 경보에 있어야 하는 라벨
}

var promDuration = regexp.MustCompile(`^(?:(\d+)y)?(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$`)

// ParseDuration은 Prometheus의 기간 표기를 초 단위까지 읽는다.
func ParseDuration(s string) (time.Duration, error) {
	m := promDuration.FindStringSubmatch(s)
	if s == "" || m == nil {
		return 0, fmt.Errorf("기간 %q", s)
	}
	const day = 24 * time.Hour
	var sum time.Duration
	for i, unit := range []time.Duration{365 * day, 7 * day, day, time.Hour, time.Minute, time.Second} {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 32)
		if err != nil || n > int64((1<<63-1-sum)/unit) {
			return 0, fmt.Errorf("기간 %q", s)
		}
		sum += time.Duration(n) * unit
	}
	return sum, nil
}

func load(r io.Reader, v any) (version string, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	if err := yaml.Load(data, v, yaml.WithKnownFields()); err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadFile, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8]), nil
}

// LoadRules는 규칙 파일을 읽는다. interval은 그룹에 평가 간격이 없을 때 쓴다.
// 재생하지 못하는 필드(keep_firing_for, limit, query_offset 등)는 무시하지 않고 ErrBadFile로 낸다.
func LoadRules(r io.Reader, interval time.Duration) (RuleFile, error) {
	var f struct {
		Groups []struct {
			Name     string            `yaml:"name"`
			Interval string            `yaml:"interval"`
			Labels   map[string]string `yaml:"labels"`
			Rules    []struct {
				Alert       string            `yaml:"alert"`
				Record      string            `yaml:"record"`
				Expr        string            `yaml:"expr"`
				For         string            `yaml:"for"`
				Labels      map[string]string `yaml:"labels"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	version, err := load(r, &f)
	if err != nil {
		return RuleFile{}, err
	}
	out := RuleFile{Version: version, Alerts: map[string][]Rule{}, records: map[string][]string{}}
	for _, g := range f.Groups {
		every := interval
		if g.Interval != "" {
			if every, err = ParseDuration(g.Interval); err != nil || every == 0 {
				return RuleFile{}, fmt.Errorf("%w: 그룹 %q의 interval %q", ErrBadFile, g.Name, g.Interval)
			}
		}
		for _, r := range g.Rules {
			if (r.Alert == "") == (r.Record == "") || r.Expr == "" {
				return RuleFile{}, fmt.Errorf("%w: 그룹 %q에 alert와 record 가운데 하나와 expr이 필요함", ErrBadFile, g.Name)
			}
			if r.Record != "" {
				out.records[r.Record] = append(out.records[r.Record], r.Expr)
				continue
			}
			rule := Rule{Expr: r.Expr, Interval: every, Labels: map[string]string{}}
			maps.Copy(rule.Labels, g.Labels)
			maps.Copy(rule.Labels, r.Labels)
			if r.For != "" {
				if rule.For, err = ParseDuration(r.For); err != nil {
					return RuleFile{}, fmt.Errorf("%w: 경보 %q의 for: %w", ErrBadFile, r.Alert, err)
				}
			}
			out.Alerts[r.Alert] = append(out.Alerts[r.Alert], rule)
		}
	}
	return out, nil
}

// LoadIncidents는 장애 기록을 읽는다. 시각이 비어 있는 것은 받고, 잘못 적은 시각은 ErrBadFile이다.
func LoadIncidents(r io.Reader) ([]Incident, error) {
	var f struct {
		Schema    string `yaml:"schema"`
		Incidents []struct {
			ID     string            `yaml:"id"`
			Start  string            `yaml:"start"`
			End    string            `yaml:"end"`
			Alerts []string          `yaml:"alerts"`
			Labels map[string]string `yaml:"labels"`
		} `yaml:"incidents"`
	}
	if _, err := load(r, &f); err != nil {
		return nil, err
	}
	if f.Schema != incidentsSchema {
		return nil, fmt.Errorf("%w: schema %q", ErrBadFile, f.Schema)
	}
	seen := map[string]bool{}
	out := make([]Incident, 0, len(f.Incidents))
	for _, i := range f.Incidents {
		if i.ID == "" || seen[i.ID] || len(i.Alerts) == 0 {
			return nil, fmt.Errorf("%w: 장애 %q에 겹치지 않는 id와 alerts가 필요함", ErrBadFile, i.ID)
		}
		seen[i.ID] = true
		inc := Incident{ID: i.ID, Alerts: i.Alerts, Labels: i.Labels}
		for _, at := range []struct {
			text string
			to   *time.Time
		}{{i.Start, &inc.Start}, {i.End, &inc.End}} {
			if at.text == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339, at.text)
			if err != nil {
				return nil, fmt.Errorf("%w: 장애 %q: %w", ErrBadFile, i.ID, err)
			}
			*at.to = t.UTC()
		}
		if inc.timed() && !inc.Start.Before(inc.End) {
			return nil, fmt.Errorf("%w: 장애 %q의 end가 start보다 늦지 않음", ErrBadFile, i.ID)
		}
		out = append(out, inc)
	}
	return out, nil
}

func (i Incident) timed() bool { return !i.Start.IsZero() && !i.End.IsZero() }

// Check는 두 규칙 파일과 장애 기록이 함께 재생할 수 있는 것인지 본다.
func Check(before, after RuleFile, incidents []Incident) error {
	// 지난 지표에는 옛 기록 규칙의 값만 있어, 바뀐 기록 규칙을 쓰는 경보는 다시 계산할 수 없다.
	if !maps.EqualFunc(before.records, after.records, slices.Equal) {
		return fmt.Errorf("%w: 두 규칙 파일의 기록 규칙(record)이 다름", ErrBadFile)
	}
	for _, i := range incidents {
		for _, name := range i.Alerts {
			if before.Alerts[name] == nil && after.Alerts[name] == nil {
				return fmt.Errorf("%w: 장애 %q의 경보 %q가 두 규칙 파일에 없음", ErrBadFile, i.ID, name)
			}
			for _, r := range slices.Concat(before.Alerts[name], after.Alerts[name]) {
				for k := range i.Labels {
					if strings.Contains(r.Labels[k], "{{") {
						return fmt.Errorf("%w: 경보 %q의 라벨 %q가 템플릿이라 장애 %q와 맞출 수 없음", ErrBadFile, name, k, i.ID)
					}
				}
			}
		}
	}
	return nil
}
