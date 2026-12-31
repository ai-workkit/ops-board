//go:build e2e

package e2e

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/candidate"
	"github.com/ai-workkit/ops-board/rules"
	"github.com/ai-workkit/ops-board/sketch"
)

const (
	workspace = "T0001"
	slackApp  = "A0001"
	approve   = "approval.approve"
	reject    = "approval.reject"
	// 실행기가 받을 액션 정의의 버전. ontology의 actions/와 다르면 실행기가 거부한다.
	blockVersion = "ab81c8a3d1eec975"
	issueVersion = "6aa4853a8d67f1db"
)

// stack은 띄워 둔 온톨로지, 승인 게이트와 한 번씩 부르는 실행기다.
type stack struct {
	dir, bin             string
	ontologyURL, gateURL string
	runtimeKey, guardKey string
	botKey               *ecdsa.PrivateKey
	ontology, gate       *program
	github               *github
	spans                *spans
	submitted            map[string]*document // 승인 문서의 파일 이름 → 제안 문서
}

func (s *stack) path(elem ...string) string {
	return filepath.Join(append([]string{s.dir}, elem...)...)
}
func (s *stack) proposals() string { return s.path("proposals") }
func (s *stack) blocklist() string { return s.path("blocklist.json") }
func (s *stack) attachment(d *document, name string) string {
	return filepath.Join(s.proposals(), d.ID+"."+name)
}

func start(t *testing.T) *stack {
	t.Helper()
	s := &stack{dir: t.TempDir(), bin: os.Getenv("E2E_BIN"), github: &github{token: "fake-" + newKey(t)}, spans: &spans{}, submitted: map[string]*document{},
		runtimeKey: newKey(t), guardKey: newKey(t)}
	if s.bin == "" {
		t.Fatal("local/e2e.sh로 실행해야 함")
	}
	githubServer, collector := httptest.NewServer(s.github), httptest.NewServer(s.spans)
	t.Cleanup(githubServer.Close)
	t.Cleanup(collector.Close)
	ontologyAddr, gateAddr := freeAddr(t), freeAddr(t)
	s.ontologyURL, s.gateURL = "http://"+ontologyAddr, "http://"+gateAddr
	toGate, toOntology := newKey(t), newKey(t)

	for _, dir := range []string{"outbox", "runs"} {
		if err := os.Mkdir(s.path(dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if s.botKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&s.botKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	s.write(t, "bot.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})))
	s.write(t, "roles.json", `{"api_version":"authz_roles.v1",
		"roles":{"admin":[],"analyst":[],"oncall":[],"ontology-editor":[],"release-approver":[],"security-approver":["team:security"],"security-oncall":[]},
		"markings":{"security":["team:security"],"data:customer":[],"pii":[]}}`)
	s.write(t, "actions.json", `{"api_version":"action_config.v1","lists":{"gateways":["`+gateway+`"],"never_block":["192.0.2.0/24"],
		"issue_containers":["`+repo+`"],"issue_labels":["performance"],"deploy_envs":[],"pr_repos":[]},"windows":{"deploy_freeze":[]}}`)
	s.ontology = s.serve(t, "ontology-api", s.ontologyURL, map[string]string{
		"ONTOLOGY_API_LISTEN_ADDRESS": ontologyAddr,
		"ONTOLOGY_API_DATABASE_URL":   os.Getenv("E2E_DATABASE_URL"),
		"ONTOLOGY_SLACK_WORKSPACE":    workspace,
		"ONTOLOGY_ROLES_FILE":         s.path("roles.json"),
		"ONTOLOGY_CALLER_KEYS_FILE":   s.write(t, "ontology-callers.json", `{"approval":["`+toOntology+`"],"guard":["`+s.guardKey+`"]}`),
		"ONTOLOGY_ACTION_CONFIG_FILE": s.path("actions.json"),
		"ONTOLOGY_BOT_KEYS_FILE":      s.path("bot.pem"),
		"ONTOLOGY_APPROVAL_URL":       s.gateURL,
		"ONTOLOGY_APPROVAL_KEY_FILE":  s.write(t, "to-gate.key", toGate),
		"ONTOLOGY_DEFINITIONS_DIR":    os.Getenv("E2E_ONTOLOGY"),
	})
	s.gate = s.serve(t, "approval-gate", s.gateURL, map[string]string{
		"APPROVAL_LISTEN":                gateAddr,
		"APPROVAL_STORE":                 "sqlite",
		"APPROVAL_SQLITE_PATH":           s.path("approval.db"),
		"APPROVAL_KEY_ID":                "e2e",
		"APPROVAL_SEED_FILE":             s.write(t, "seed.key", newKey(t)),
		"APPROVAL_MAX_TTL_SECS":          "86400",
		"APPROVAL_RULES_FILE":            s.write(t, "rules.json", `{"create_issue":{"min_approvals":1,"skip_sign_rules":true},"block_ip":{"min_approvals":2,"skip_sign_rules":true}}`),
		"APPROVAL_USERS_FILE":            s.write(t, "users.json", `{"T0001/U0001":"person:alice","T0001/U0002":"person:bob","T0001/U0003":"person:carol"}`),
		"APPROVAL_OWNERS_FILE":           s.write(t, "owners.json", `{"jira_project_owners":{},"repo_owned_by":{"`+repo+`":"team:devex"}}`),
		"APPROVAL_SLACK_APP_ID":          slackApp,
		"APPROVAL_CALLER_KEYS_FILE":      s.write(t, "gate-callers.json", `{"ontology":["`+toGate+`"],"runtime":["`+s.runtimeKey+`"]}`),
		"APPROVAL_PROPOSAL_API_URL":      s.ontologyURL,
		"APPROVAL_PROPOSAL_API_KEY_FILE": s.write(t, "to-ontology.key", toOntology),
		"APPROVAL_OUTBOX_DIR":            s.path("outbox"),
		"APPROVAL_OTLP_TRACES_URL":       collector.URL + "/v1/traces",
		"APPROVAL_SEND_DECISIONS":        "true",
	})

	s.write(t, "blocklist.json", `{"version":1,"entries":[]}`)
	pubkey := s.run(t, "approval-pubkey", "-key-id", "e2e", "-seed-file", s.path("seed.key"))
	s.write(t, "guard.toml", fmt.Sprintf(`
[approval]
min_approvers = 1
max_ttl_secs = 86400
clock_skew_secs = 0
%s
[[exec.allow]]
action = "block_ip"
version = %q
targets = ["203.0.113.*"]
approvals = 2
[[exec.allow]]
action = "create_issue"
version = %q
targets = [%q]
approvals = 1
[exec.lists]
gateways = [%q]
never_block = ["192.0.2.0/24"]
issue_containers = [%q]
issue_labels = ["performance"]
[exec.github]
base_url = %q
login = %q
token_file = %q
[exec.block_ip]
readback_attempts = 3
readback_interval_ms = 100
[[exec.block_ip.gateways]]
name = %q
file = %q
[exec.ontology]
base_url = %q
key_file = %q
`, pubkey, blockVersion, issueVersion, repo, gateway, repo, githubServer.URL, githubLogin, s.write(t, "github.token", s.github.token),
		gateway, s.blocklist(), s.ontologyURL, s.write(t, "guard.key", s.guardKey)))
	s.run(t, "bot-guard", "exec", "init", "--store", s.path("exec.db"))
	// 실행기는 저장소를 만든 초까지의 승인을 거부한다.
	time.Sleep(time.Second)
	return s
}

func (s *stack) write(t *testing.T, name, content string) string {
	t.Helper()
	if err := os.WriteFile(s.path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return s.path(name)
}

func newKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func decode(t *testing.T, data []byte, to any) {
	t.Helper()
	if err := json.Unmarshal(data, to); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
}

// program은 띄워 둔 서버 하나다.
type program struct {
	cmd  *exec.Cmd
	done chan error
}

// serve는 서버를 띄우고 readyz가 200일 때까지 기다린다. 호스트의 환경 변수는 물려주지 않는다.
func (s *stack) serve(t *testing.T, name, base string, env map[string]string) *program {
	t.Helper()
	log, err := os.Create(s.path(name + ".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(s.bin, name))
	cmd.Stdout, cmd.Stderr, cmd.Env = log, log, []string{"HOME=" + s.dir}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &program{cmd: cmd, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() {
		p.stop(t)
		_ = log.Close()
		if data, err := os.ReadFile(log.Name()); err == nil && t.Failed() {
			t.Logf("%s:\n%s", name, data)
		}
	})
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if resp, err := http.Get(base + "/readyz"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p
			}
		}
	}
	t.Fatalf("%s가 준비되지 않음", name)
	return nil
}

func (p *program) stop(t *testing.T) {
	t.Helper()
	if p.cmd == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("%s: %v", filepath.Base(p.cmd.Path), err)
		}
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Errorf("%s가 멈추지 않음", filepath.Base(p.cmd.Path))
	}
	p.cmd = nil
}

// run은 명령 하나를 부르고 표준 출력을 준다. 종료 코드가 0이 아니면 멈춘다.
func (s *stack) run(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.bin, name), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, args[0], err, stderr.String())
	}
	return out
}

func (s *stack) opsboard(t *testing.T, args ...string) []byte {
	t.Helper()
	return s.run(t, "opsboard", append(args, "--spans-out", s.path("ops-board.jsonl"), "--bot-version", "e2e", "--trigger", "human", "--data-scope", "internal")...)
}

func slowCandidate(t *testing.T, db, method, route string) string {
	t.Helper()
	store, err := candidate.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	records, err := store.Apply(t.Context(), candidate.Evaluation{RuleID: "slow-p50", RuleVersion: "e2e", Report: rules.Report{
		Date: now.AddDate(0, 0, -1).UTC().Format(time.DateOnly), Collected: true,
		Endpoints: []rules.Endpoint{{Key: sketch.Key{Service: "demo-shop", Method: method, Route: route}, Verdict: rules.Satisfied, LevelMS: 500, SlowDays: 9}},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}
	return records[0].Fingerprint
}

func (s *stack) sql(t *testing.T, query string) string {
	t.Helper()
	cmd := exec.Command("docker", "exec", "-i", os.Getenv("E2E_DB"), "psql", "-qXtA", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "ontology")
	cmd.Stdin = strings.NewReader(query)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s *stack) count(t *testing.T, table string) int {
	t.Helper()
	n, err := strconv.Atoi(s.sql(t, "SELECT count(*) FROM "+table))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// seed는 수집기 대신 사람, 팀, 제안의 근거를 온톨로지에 넣는다.
func (s *stack) seed(t *testing.T, documents ...*document) {
	t.Helper()
	var sql strings.Builder
	object := func(id, props string) {
		table, _, _ := strings.Cut(id, ":")
		literal := "'" + strings.ReplaceAll(id, "'", "''") + "'"
		fmt.Fprintf(&sql, `INSERT INTO obj_%[1]s SELECT (jsonb_populate_record(NULL::obj_%[1]s, jsonb_build_object('id', %[2]s, 'source_system', 'e2e',
			'source_version', '1', 'observed_at', now(), 'markings', '{}'::text[], 'valid_from', now(), 'recorded_at', now()) || '%[3]s')).*;`+"\n", table, literal, props)
	}
	for _, team := range []string{"security", "devex"} {
		object("team:"+team, `{"slug":"`+team+`","name":"`+team+`"}`)
	}
	for id, slack := range map[string]string{"person:alice": alice, "person:bob": bob, "person:carol": carol} {
		object(id, `{"active":true,"display_name":"`+slack+`","slack_user_id":"`+slack+`"}`)
		for _, team := range []string{"security", "devex"} {
			fmt.Fprintf(&sql, "INSERT INTO link_member_of (from_id, to_id, source_version, observed_at) VALUES ('%s', 'team:%s', '1', now());\n", id, team)
		}
	}
	seen := map[string]bool{}
	for _, d := range documents {
		for _, id := range append(slices.Clone(d.Evidence), d.param(t, "evidence")) {
			if !seen[id] {
				seen[id] = true
				object(id, `{}`)
			}
		}
	}
	s.sql(t, sql.String())
}

// submission은 온톨로지가 받은 제안과 카드의 버튼이다.
type submission struct {
	id      string
	buttons map[string]string // action_id → value
}

// submit은 런타임이 하듯 제안 문서를 봇 토큰으로 온톨로지에 낸다.
func (s *stack) submit(t *testing.T, d *document) *submission {
	t.Helper()
	attachments := []map[string]any{}
	for _, a := range d.Attachments {
		content, err := os.ReadFile(s.attachment(d, a.Name))
		if err != nil {
			t.Fatal(err)
		}
		attachments = append(attachments, map[string]any{"name": a.Name, "content": content})
	}
	body, err := json.Marshal(map[string]any{"action": d.ActionType, "params": d.Params, "reason": d.Reason, "evidence_refs": d.Evidence, "attachments": attachments})
	if err != nil {
		t.Fatal(err)
	}
	trace := newKey(t)[:32]
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.ontologyURL+"/v1/proposals", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.botToken(t, trace, d.ActionType))
	req.Header.Set("traceparent", "00-"+trace+"-"+trace[:16]+"-01")
	status, answered := do(t, req)
	if status != http.StatusOK {
		t.Fatalf("제안 접수 %d: %s", status, answered)
	}
	var receipt struct {
		ID      string `json:"proposal_id"`
		Message any    `json:"message"`
	}
	decode(t, answered, &receipt)
	p := &submission{id: receipt.ID, buttons: map[string]string{}}
	findButtons(receipt.Message, p.buttons)
	if p.id == "" || p.buttons[approve] == "" || p.buttons[reject] == "" {
		t.Fatalf("승인 카드가 아님: %s", answered)
	}
	d.proposal = p.id
	sum := sha256.Sum256([]byte(p.id))
	s.submitted[hex.EncodeToString(sum[:])+".json"] = d
	return p
}

func findButtons(v any, to map[string]string) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			findButtons(item, to)
		}
	case map[string]any:
		if id, ok := v["action_id"].(string); ok {
			to[id], _ = v["value"].(string)
		}
		for _, item := range v {
			findButtons(item, to)
		}
	}
}

func do(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

// botToken은 런타임이 봇의 실행마다 만드는 wltoken.v1이다.
func (s *stack) botToken(t *testing.T, trace, action string) string {
	t.Helper()
	encode := base64.RawURLEncoding.EncodeToString
	point, err := s.botKey.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	kid := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + encode(point[1:33]) + `","y":"` + encode(point[33:]) + `"}`))
	now, requester := time.Now().Unix(), "slack:"+workspace+"/"+alice
	header, _ := json.Marshal(map[string]any{"alg": "ES256", "typ": "wltoken.v1+jwt", "kid": encode(kid[:])})
	claims, _ := json.Marshal(map[string]any{
		"iss": "bot-runtime", "aud": []string{"ontology"}, "sub": "bot:ops-board", "iat": now, "exp": now + 300, "jti": newKey(t)[:32],
		"bot_version": "0123456789abcdef", "trace_id": trace, "trigger": "human", "on_behalf_of": requester,
		"act_chain": []string{requester, "bot:ops-board"}, "owner": "devex", "data_scope": "internal", "scope": "propose", "actions": []string{action},
	})
	signed := encode(header) + "." + encode(claims)
	sum := sha256.Sum256([]byte(signed))
	r, v, err := ecdsa.Sign(rand.Reader, s.botKey, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + encode(append(r.FillBytes(make([]byte, 32)), v.FillBytes(make([]byte, 32))...))
}

// answer는 게이트가 클릭에 준 답이다.
type answer struct {
	Status        int
	Outcome, Code string
}

func (a answer) want(t *testing.T, outcome, code string) {
	t.Helper()
	if a.Status != http.StatusOK || a.Outcome != outcome || a.Code != code {
		t.Fatalf("클릭의 답 %+v, 기대값 %s %s", a, outcome, code)
	}
}

// wantClosed는 끝난 제안의 클릭인지 본다. 게이트가 거부하거나, 온톨로지가 더 내주지 않아 503이다.
func (a answer) wantClosed(t *testing.T) {
	t.Helper()
	if a.Outcome != "refused" && a.Code != "proposal_unavailable" {
		t.Errorf("끝난 제안의 클릭을 받음: %+v", a)
	}
}

// click은 관문이 하듯 Slack의 버튼 클릭을 게이트에 전한다.
func (s *stack) click(t *testing.T, p *submission, user, action string) answer {
	body, err := json.Marshal(map[string]any{
		"type": "block_actions", "api_app_id": slackApp, "team": map[string]string{"id": workspace},
		"user":    map[string]string{"id": user, "team_id": workspace},
		"actions": []map[string]string{{"type": "button", "action_id": action, "value": p.buttons[action], "action_ts": fmt.Sprintf("%.6f", float64(time.Now().UnixMicro())/1e6)}},
	})
	if err != nil {
		t.Error(err)
		return answer{}
	}
	const path, caller = "/v1/interactions", "runtime"
	at := strconv.FormatInt(time.Now().Unix(), 10)
	key, _ := hex.DecodeString(s.runtimeKey)
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "ai-workkit/request/v1\x00%s\n%s\n%s\n%s\n%s", caller, at, http.MethodPost, path, body)
	req, err := http.NewRequest(http.MethodPost, s.gateURL+path, bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return answer{}
	}
	req.Header.Set("X-Ai-Workkit-Caller", caller)
	req.Header.Set("X-Ai-Workkit-Timestamp", at)
	req.Header.Set("X-Ai-Workkit-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return answer{}
	}
	defer func() { _ = resp.Body.Close() }()
	a := answer{Status: resp.StatusCode}
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		t.Error(err)
	}
	return a
}

var alreadyUsed = regexp.MustCompile(`(?m)^bot-guard: refused: already_used:`)

// execute는 outbox의 승인 문서를 모두 실행기에 한 번씩 준다. 이미 쓴 문서는 거부돼야 하고, 새로 실행한 수가 want여야 한다.
func (s *stack) execute(t *testing.T, want int) {
	t.Helper()
	files, err := filepath.Glob(s.path("outbox", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	executed := 0
	for _, file := range files {
		d := s.submitted[filepath.Base(file)]
		if d == nil {
			t.Fatalf("모르는 승인 문서 %s", file)
		}
		args := []string{"exec", "run", "--config", s.path("guard.toml"), "--store", s.path("exec.db"), "--envelope", file}
		for _, a := range d.Attachments {
			args = append(args, "--attachment", a.Name+"="+s.attachment(d, a.Name))
		}
		cmd := exec.Command(filepath.Join(s.bin, "bot-guard"), args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		s.appendRun(t, "guard.jsonl", out)
		switch {
		case err == nil:
			executed++
		case cmd.ProcessState.ExitCode() != 125 || !alreadyUsed.Match(stderr.Bytes()):
			t.Fatalf("실행기: %v\n%s", err, stderr.String())
		}
	}
	if executed != want {
		t.Errorf("승인 문서 %d개에서 새로 실행한 것 %d, 기대값 %d", len(files), executed, want)
	}
}

func (s *stack) appendRun(t *testing.T, name string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(s.path("runs", name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
}

// writeApprovalRuns는 게이트가 OTLP로 보낸 사건을 block-records가 읽는 기록 파일로 적는다.
func (s *stack) writeApprovalRuns(t *testing.T) {
	t.Helper()
	for _, run := range s.spans.all() {
		line, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		s.appendRun(t, "approval.jsonl", append(line, '\n'))
	}
}
