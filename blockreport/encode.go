package blockreport

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ai-workkit/ops-board/block"
)

type jsonRecords struct {
	Schema    string         `json:"schema"`
	AsOf      string         `json:"as_of"`
	Proposals []jsonProposal `json:"proposals"`
	Gateways  []jsonGateway  `json:"gateways"`
}

type jsonProposal struct {
	ID           string         `json:"id"`
	SubmittedAt  string         `json:"submitted_at"`
	ApprovedAt   []string       `json:"approved_at"`
	Execution    *jsonExecution `json:"execution"`
	WrongBlockAt *string        `json:"wrong_block_at"`
	Content      string         `json:"content_sha256,omitempty"`
}

type jsonExecution struct {
	StartedAt  string `json:"started_at"`
	Result     string `json:"result"`
	ReadbackOK *bool  `json:"readback_ok"`
}

type jsonGateway struct {
	Name       string     `json:"name"`
	ObservedAt string     `json:"observed_at"`
	Rules      []jsonRule `json:"rules"`
}

type jsonRule struct {
	CIDR      string  `json:"cidr"`
	ExpiresAt *string `json:"expires_at"`
}

func optional(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := stamp(*t)
	return &s
}

// Encode는 ops-board.block_records.v1 한 줄을 만든다. 시각은 초로 내린다. 같은 기록이면 같은 바이트다.
// Load가 거부할 기록은 만들지 않고 ErrBadRecords를 돌려준다.
func (r Records) Encode() ([]byte, error) {
	out := jsonRecords{Schema: recordsSchema, AsOf: stamp(r.AsOf), Proposals: []jsonProposal{}, Gateways: []jsonGateway{}}
	for _, p := range slices.SortedFunc(slices.Values(r.Proposals), func(a, b Proposal) int { return cmp.Compare(a.ID, b.ID) }) {
		row := jsonProposal{ID: p.ID, SubmittedAt: stamp(p.SubmittedAt), ApprovedAt: []string{}, WrongBlockAt: optional(p.WrongBlockAt),
			Content: p.ContentSHA256}
		for _, at := range p.ApprovedAt {
			row.ApprovedAt = append(row.ApprovedAt, stamp(at))
		}
		if e := p.Execution; e != nil {
			row.Execution = &jsonExecution{StartedAt: stamp(e.StartedAt), Result: e.Result, ReadbackOK: e.ReadbackOK}
		}
		out.Proposals = append(out.Proposals, row)
	}
	for _, g := range slices.SortedFunc(slices.Values(r.Gateways), func(a, b Gateway) int { return cmp.Compare(a.Name, b.Name) }) {
		row := jsonGateway{Name: g.Name, ObservedAt: stamp(g.ObservedAt), Rules: []jsonRule{}}
		for _, rule := range slices.SortedStableFunc(slices.Values(g.Rules), func(a, b Rule) int { return block.ComparePrefix(a.CIDR, b.CIDR) }) {
			row.Rules = append(row.Rules, jsonRule{CIDR: rule.CIDR.String(), ExpiresAt: optional(rule.ExpiresAt)})
		}
		out.Gateways = append(out.Gateways, row)
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("blockreport: 차단 기록 만들기: %w", err)
	}
	data = append(data, '\n')
	if _, err := Load(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return data, nil
}

// ReadbackFailed는 적용 뒤 다시 읽은 결과가 어긋난(readback_ok가 false인) 제안의 ID다.
// 확인하지 않은 것(null)은 넣지 않는다.
func (r Records) ReadbackFailed() []string {
	var out []string
	for _, p := range r.Proposals {
		if e := p.Execution; e != nil && e.ReadbackOK != nil && !*e.ReadbackOK {
			out = append(out, p.ID)
		}
	}
	slices.Sort(out)
	return out
}
