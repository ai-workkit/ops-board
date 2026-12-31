package alert

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/internal/sqlitedb"
)

// send는 실행 하나가 낼 알림을 고르고 내보낸 것으로 남기기까지다. 돌려주는 것이 그 실행이 올릴 카드다.
func send(t *testing.T, s *Store, run string) []Notice {
	t.Helper()
	got, err := s.Claimed(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 0 {
		return got
	}
	return claim(t, s, run, due(t, s))
}

// claim은 found 가운데 run이 맡은 것이다.
func claim(t *testing.T, s *Store, run string, found []Notice) []Notice {
	t.Helper()
	var ids []string
	for _, n := range found {
		ids = append(ids, n.ID)
	}
	mine, err := s.Claim(t.Context(), run, ids, at)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(found, func(n Notice) bool { return !slices.Contains(mine, n.ID) })
}

// 남긴 뒤 글을 올리기 전에 죽은 실행은 다시 시도할 때 같은 알림을 낸다. 다른 실행은 내지 않는다.
func TestRetryOfSameRunSendsAgain(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Page)
	first := send(t, s, "run-1")
	if len(first) != 1 {
		t.Fatalf("첫 시도의 알림 %+v", first)
	}
	if other := send(t, s, "run-2"); len(other) != 0 {
		t.Errorf("다른 실행이 다시 냄: %+v", other)
	}
	if again := send(t, s, "run-1"); len(again) != 1 || again[0] != first[0] {
		t.Errorf("다시 시도한 실행의 알림 %+v, 기대값 %+v", again, first)
	}
}

// 두 실행이 같은 알림을 함께 골라도 먼저 남긴 쪽만 낸다.
func TestClaimOnlyOneRunSends(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Ticket)
	a, b := due(t, s), due(t, s)
	if got := claim(t, s, "run-1", a); len(got) != 1 {
		t.Fatalf("먼저 남긴 실행: %+v", got)
	}
	if got := claim(t, s, "run-2", b); len(got) != 0 {
		t.Errorf("늦은 실행도 냄: %+v", got)
	}
	// 같은 실행의 두 번째 호출은 같은 것을 돌려준다.
	if got := claim(t, s, "run-1", a); len(got) != 1 {
		t.Errorf("같은 실행: %+v", got)
	}
}

// ticket을 고른 사이에 다른 실행이 page를 냈으면 낮은 심각도의 알림은 내지 않는다.
func TestClaimSkipsTicketAfterPage(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Ticket)
	late := due(t, s)
	observeAt(t, s, time.Minute, Firing, Page)
	send(t, s, "run-2")
	if got := claim(t, s, "run-1", late); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

// 명령이 MarkNotified로 남긴 알림은 실행 id가 없다. 어느 실행도 다시 내지 않는다.
func TestClaimSkipsNoticeOfCommand(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Page)
	found := due(t, s)
	notify(t, s)
	if got := claim(t, s, "run-1", found); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	if got := send(t, s, "run-1"); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

// 다시 낼 때의 심각도와 종류는 남긴 때의 것이다. 그 사이에 오른 심각도는 다른 알림으로 나간다.
func TestClaimedKeepsSeverityAndKind(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Ticket)
	first := send(t, s, "run-1")
	observeAt(t, s, time.Minute, Firing, Page)
	next := send(t, s, "run-2")
	if len(next) != 1 || next[0].Severity != Page || next[0].Kind != KindEscalated {
		t.Fatalf("오른 심각도의 알림 %+v", next)
	}
	again := send(t, s, "run-1")
	if len(again) != 1 || again[0].ID != first[0].ID || again[0].Severity != Ticket || again[0].Kind != KindFired {
		t.Errorf("%+v", again)
	}
	if again := send(t, s, "run-2"); len(again) != 1 || again[0] != next[0] {
		t.Errorf("%+v", again)
	}
}

func TestClaimRejects(t *testing.T) {
	s := open(t)
	observeAt(t, s, 0, Firing, Page)
	id := due(t, s)[0].ID
	if got, err := s.Claim(t.Context(), "run-1", []string{id, "x"}, at); !errors.Is(err, ErrBadNotice) || got != nil {
		t.Errorf("%v %v", got, err)
	}
	if got, err := s.Claim(t.Context(), "run-1", []string{id, Fingerprint("a", "b") + "-1-page"}, at); !errors.Is(err, ErrBadNotice) || got != nil {
		t.Errorf("%v %v", got, err)
	}
	if got, err := s.Claim(t.Context(), "", []string{id}, at); err == nil || got != nil {
		t.Errorf("빈 실행 id: %v %v", got, err)
	}
	if got, err := s.Claimed(t.Context(), ""); err == nil || got != nil {
		t.Errorf("빈 실행 id: %v %v", got, err)
	}
	if got := due(t, s); len(got) != 1 {
		t.Errorf("일부만 남김: %+v", got)
	}
}

// schema3은 지금 배포된 코드가 만든 파일이다. 이미 낸 page 알림이 하나 있다.
func schema3(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alerts.db")
	db, err := sqlitedb.Open(t.Context(), path, []string{schemaSQL, schemaV2SQL, schemaV3SQL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint("slo-burn", "demo-shop-latency")
	for _, q := range []string{
		`INSERT INTO occurrence (fingerprint, number, rule_id, rule_version, subject, service, severity, code, fired_at)
			VALUES (?, 1, 'slo-burn', 'v1', 'demo-shop-latency', 'demo-shop', 'page', 'burn_1h_5m', ?)`,
		`INSERT INTO notice (fingerprint, number, severity, kind, notified_at) VALUES (?, 1, 'page', 'fired', ?)`,
	} {
		if _, err := db.ExecContext(t.Context(), q, fp, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// 스키마를 올려도 이미 낸 알림은 다시 나가지 않고, 새 발생은 나간다.
func TestOpenUpgradesSchema3(t *testing.T) {
	s, err := Open(t.Context(), schema3(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	observeAt(t, s, time.Minute, Firing, Page)
	if got := send(t, s, "run-1"); len(got) != 0 {
		t.Errorf("이미 낸 알림: %+v", got)
	}
	observeAt(t, s, 2*time.Minute, OK, "")
	observeAt(t, s, 3*time.Minute, Firing, Page)
	if got := send(t, s, "run-1"); len(got) != 1 || got[0].Number != 2 {
		t.Errorf("새 발생: %+v", got)
	}
}

// 읽는 명령은 쓰는 명령을 돌리지 않아도 지금 배포된 파일을 읽고, 파일을 바꾸지 않는다.
func TestOpenReadOnlyReadsSchema3(t *testing.T) {
	s, err := OpenReadOnly(t.Context(), schema3(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got, err := s.PeriodStats(t.Context(), at, at.Add(time.Second)); err != nil || got.Page != 1 {
		t.Errorf("%+v %v", got, err)
	}
	if got := occurrences(t, s); len(got) != 1 {
		t.Errorf("%+v", got)
	}
	var version int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Errorf("스키마 버전 %d %v", version, err)
	}
}
