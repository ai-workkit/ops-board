package blockreport

import (
	"slices"
	"strings"
	"testing"

	"github.com/ai-workkit/ops-board/alert"
)

// 온톨로지를 거친 제안은 내용으로 짝을 찾고, 짝을 가를 수 없으면 빠졌다고 하지 않는다.
func TestLinkProposals(t *testing.T) {
	docA, docB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	a, b, other := ContentSHA256("203.0.113.7/32", "이유 1"), ContentSHA256("203.0.113.8/32", "이유 1"), ContentSHA256("203.0.113.7/32", "이유 2")
	accepted := func(n string, content string) Proposal {
		return Proposal{ID: "p-" + strings.Repeat(n, 32), ContentSHA256: content}
	}
	for name, c := range map[string]struct {
		records          []Proposal
		contents         map[string]string
		missing, unknown []string
	}{
		"both_linked":          {[]Proposal{accepted("1", a), accepted("2", b)}, map[string]string{docA: a, docB: b}, nil, nil},
		"one_not_submitted":    {[]Proposal{accepted("1", a)}, map[string]string{docA: a, docB: b}, []string{docB}, nil},
		"by_someone_else":      {[]Proposal{accepted("1", a), accepted("2", other)}, map[string]string{docA: a, docB: b}, []string{docB}, nil},
		"no_document":          {[]Proposal{accepted("1", a), accepted("2", b)}, map[string]string{docA: a}, nil, []string{docB}},
		"no_documents":         {[]Proposal{accepted("1", a)}, nil, nil, []string{docA, docB}},
		"record_has_no_hash":   {[]Proposal{accepted("1", a), accepted("2", "")}, map[string]string{docA: a, docB: b}, nil, []string{docB}},
		"all_records_claimed":  {[]Proposal{accepted("1", a)}, map[string]string{docA: a}, []string{docB}, nil},
		"nothing_recorded":     {nil, nil, []string{docA, docB}, nil},
		"document_ids":         {[]Proposal{{ID: docA}}, nil, []string{docB}, nil},
		"one_record_for_two":   {[]Proposal{accepted("1", a)}, map[string]string{docA: a, docB: a}, []string{docB}, nil},
		"document_id_and_hash": {[]Proposal{{ID: docA, ContentSHA256: a}}, map[string]string{docB: a}, []string{docB}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			in := input(Records{AsOf: asOf, Proposals: c.records, Gateways: []Gateway{{Name: "edge", ObservedAt: observed}}})
			in.Proposed = []alert.BlockProposal{{ID: docA, Gateway: "edge"}, {ID: docB, Gateway: "edge"}}
			in.Contents = c.contents
			got := build(t, in)
			if !slices.Equal(got.MissingInRecords, c.missing) || !slices.Equal(got.UnknownInRecords, c.unknown) {
				t.Errorf("missing %v, unknown %v", got.MissingInRecords, got.UnknownInRecords)
			}
		})
	}
}

// 경계를 옮긴 다른 값이 같은 해시가 되지 않는다.
func TestContentSHA256Boundary(t *testing.T) {
	if ContentSHA256("a", "bc") == ContentSHA256("ab", "c") {
		t.Error("같은 해시")
	}
}

func TestLoadRecordsContent(t *testing.T) {
	sum := ContentSHA256("203.0.113.7/32", "이유")
	with := func(v string) string {
		return strings.Replace(oneRecord, `"wrong_block_at":null`, `"wrong_block_at":null,"content_sha256":`+v, 1)
	}
	got, err := Load(strings.NewReader(with(`"` + sum + `"`)))
	if err != nil || got.Proposals[0].ContentSHA256 != sum {
		t.Fatalf("%+v %v", got, err)
	}
	data, err := got.Encode()
	if err != nil || !strings.Contains(string(data), `"content_sha256":"`+sum+`"`) {
		t.Errorf("%s %v", data, err)
	}
	for _, v := range []string{`null`, `""`, `"abc"`, `1`} {
		if _, err := Load(strings.NewReader(with(v))); err == nil {
			t.Errorf("받음: %s", v)
		}
	}
}
