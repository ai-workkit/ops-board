package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const ontologyID = "p-0123456789abcdef0123456789abcdef"

// blockDocument는 propose block이 낸 문서에서 짝을 찾는 데 쓰는 필드다. 이유는 proposedRun의 것과 같다.
func blockDocument(id, cidr, reason string) string {
	return `{"schema":"ops-board.action_proposal.v1","id":"` + id + `","action_type":"block_ip","params":{"cidr":"` + cidr +
		`","ttl":3600,"gateway":"local-envoy","evidence":"alert:f"},"reason":"` + reason + `"}`
}

// 온톨로지가 새 ID를 붙인 제안은 제안 문서를 주면 짝을 찾고, 주지 않으면 모른다고 낸다.
func TestBlockReportLinksOntologyID(t *testing.T) {
	d := newBlockReportDir(t, blockReportWeekStart.Add(time.Hour), blockReportWeekStart.Add(2*time.Hour))
	r := newRecordsDir(t, proposedRun(ontologyID, blockAt))
	if got := runAt(t, blockReportNow, r.args("--out", d.records())...); got.code != exitOK {
		t.Fatalf("%+v", got)
	}
	out, stderr := d.report(t)
	both := []string{blockReportID(0), blockReportID(1)}
	if len(out.MissingInRecords) != 0 || !slices.Equal(out.UnknownInRecords, both) || !strings.Contains(stderr, "기록과 짝을 모르는 제안 2") {
		t.Fatalf("%+v, stderr = %s", out, stderr)
	}
	wantAttrs(t, oneSpan(t, d.spans()), map[string]any{"bot.ops_board.missing": int64(0), "bot.ops_board.unlinked": int64(2)})

	docs := t.TempDir()
	writeFile(t, filepath.Join(docs, blockReportID(0)+".json"), blockDocument(blockReportID(0), "203.0.113.7/32", "planted-reason"))
	out, _ = d.report(t, "--proposals", docs)
	if len(out.MissingInRecords) != 1 || out.MissingInRecords[0] != blockReportID(1) || len(out.UnknownInRecords) != 0 {
		t.Errorf("%+v", out)
	}
}

func TestBlockReportBadDocument(t *testing.T) {
	good := blockDocument(blockReportID(0), "203.0.113.7/32", "planted-reason")
	for name, doc := range map[string]string{
		"broken":       "{",
		"other_id":     strings.Replace(good, blockReportID(0), blockReportID(1), 1),
		"other_action": strings.Replace(good, "block_ip", "mute_alert", 1),
		"other_cidr":   strings.Replace(good, "203.0.113.7", "203.0.113.9", 1),
		"no_reason":    strings.Replace(good, "planted-reason", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			d := newBlockReportDir(t, blockReportWeekStart.Add(time.Hour))
			d.write(t, "", emptyGateway)
			docs := t.TempDir()
			writeFile(t, filepath.Join(docs, blockReportID(0)+".json"), doc)
			if code, stdout, stderr := d.run(t, "--proposals", docs); code != exitFail || stdout != "" || strings.Contains(stderr, "planted") {
				t.Errorf("code = %d, stdout = %s, stderr = %s", code, stdout, stderr)
			}
		})
	}
	d := newBlockReportDir(t, blockReportWeekStart.Add(time.Hour))
	d.write(t, "", emptyGateway)
	if code, _, _ := d.run(t, "--proposals", filepath.Join(os.TempDir(), "ops-board-no-such-dir")); code != exitFail {
		t.Errorf("없는 폴더: code = %d", code)
	}
}
