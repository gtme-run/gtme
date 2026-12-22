package e2e

// M39 acceptance (SPEC §11, ADR-070), offline: `as:` names what a step
// writes instead of its adapter's output names, and two steps using one
// adapter on the same records are cached apart.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// askBinding provides one namespaced field and one optional one.
const askBinding = `id: fixture/ask
version: 1
role: enrich
entity_type: person
needs:
  type: object
  required: [email]
  properties:
    email: { type: string }
provides:
  type: object
  additionalProperties: false
  properties:
    ask.answers: { type: string, enum: [screened, detailed] }
    ask.note: { type: string }
config_schema:
  type: object
  additionalProperties: false
  properties:
    question: { type: string }
    base_url: { type: string }
freshness_days: 30
keep_payloads: true
request:
  method: GET
  url: "{{config.base_url}}/ask"
  query:
    email: "{{record.email}}"
    question: "{{config.question}}"
extract:
  records: result
  fields:
    ask.answers: answer
    ask.note: note
cost:
  per: record
  amount_usd: 0.01
`

const askFixtures = `{
  "config": {"question": "screened"},
  "input": {"email": "jane.doe@acme.com"},
  "responses": [
    {"match": "GET /ask", "status": 200, "body": {"result": {"answer": "screened", "note": "from the fixture"}}}
  ]
}`

// askServer answers a question with the question's own text, so a value
// says which step asked for it, and counts the calls per question.
type askServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls map[string]int
	note  bool
}

func newAskServer(t *testing.T, note bool) *askServer {
	t.Helper()
	s := &askServer{calls: map[string]int{}, note: note}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("question")
		s.mu.Lock()
		s.calls[q]++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if s.note {
			fmt.Fprintf(w, `{"result":{"answer":%q,"note":"note on %s"}}`, q, q)
			return
		}
		fmt.Fprintf(w, `{"result":{"answer":%q}}`, q)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *askServer) count(question string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[question]
}

func askStep(id, question, url, extra string) string {
	return `  - id: ` + id + `
    use: fixture/ask
    with: { question: ` + question + `, base_url: ` + jsonString(url) + ` }
` + extra
}

const askHead = `name: asks
source:
  use: csv/source
  with:
    path: people.csv
steps:
`

const asDetail = "    as: { ask.answers: detail.answers }\n"

func newAskHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.write("people.csv", peopleCSV)
	h.writeBindingDir("fixture-ask", askBinding, askFixtures, nil)
	return h
}

// cachedAt counts a run's skipped_cache events at a step.
func cachedAt(h *harness, runID, step string) int {
	h.t.Helper()
	return h.queryInt(`SELECT count(*) FROM step_events WHERE run_id = ? AND step_id = ? AND event = 'skipped_cache'`, runID, step)
}

// TestTwoStepsOneAdapterShareTheCacheWithoutAs is the behavior `as:` exists
// for, and what a pipeline without it keeps doing: the second ask is
// skipped on the first run, because the first one's answer is the
// adapter's answer for the record.
func TestTwoStepsOneAdapterShareTheCacheWithoutAs(t *testing.T) {
	for _, note := range []bool{true, false} {
		t.Run(fmt.Sprintf("optional returned %v", note), func(t *testing.T) {
			srv := newAskServer(t, note)
			h := newAskHarness(t)
			h.write("asks.yaml", askHead+askStep("screen", "screened", srv.URL, "")+askStep("detail", "detailed", srv.URL, ""))
			h.mustRun("run", "asks.yaml")
			if s, d := srv.count("screened"), srv.count("detailed"); s != 3 || d != 0 {
				t.Errorf("calls: screened %d, detailed %d; want 3 and 0", s, d)
			}
		})
	}
}

// TestAsCachesTwoStepsApart: with `as:` on one of them both steps dispatch
// on the first run and both are cached on the second, in either order, and
// whether or not the optional field is ever returned.
func TestAsCachesTwoStepsApart(t *testing.T) {
	for _, note := range []bool{true, false} {
		for _, asFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("optional returned %v, as first %v", note, asFirst), func(t *testing.T) {
				srv := newAskServer(t, note)
				h := newAskHarness(t)
				steps := []string{askStep("screen", "screened", srv.URL, ""), askStep("detail", "detailed", srv.URL, asDetail)}
				if asFirst {
					steps[0], steps[1] = steps[1], steps[0]
				}
				h.write("asks.yaml", askHead+strings.Join(steps, ""))

				h.mustRun("run", "asks.yaml")
				if s, d := srv.count("screened"), srv.count("detailed"); s != 3 || d != 3 {
					t.Fatalf("first run calls: screened %d, detailed %d; want 3 and 3", s, d)
				}
				h.mustRun("run", "asks.yaml")
				if s, d := srv.count("screened"), srv.count("detailed"); s != 3 || d != 3 {
					t.Errorf("after the second run calls: screened %d, detailed %d; want 3 and 3", s, d)
				}
				second := runIDOf(t, h)
				for _, step := range []string{"screen", "detail"} {
					if n := cachedAt(h, second, step); n != 3 {
						t.Errorf("%s skipped_cache on the second run = %d, want 3", step, n)
					}
				}

				// Each answer is current under its own name.
				for field, want := range map[string]string{"ask.answers": "screened", "detail.answers": "detailed"} {
					got := h.queryStrings(`SELECT DISTINCT value FROM current_values WHERE field = ?`, field)
					if len(got) != 1 || got[0] != want {
						t.Errorf("current %s = %v, want [%s]", field, got, want)
					}
				}
			})
		}
	}
}

// TestAsWritesOnlyTheMappedName: the mapped step writes nothing under the
// adapter's name, the source is still the adapter, an unmapped field keeps
// its name, the raw response is kept as it came, and a later step reads the
// mapped name.
func TestAsWritesOnlyTheMappedName(t *testing.T) {
	srv := newAskServer(t, true)
	h := newAskHarness(t)
	h.write("asks.yaml", askHead+askStep("detail", "detailed", srv.URL, asDetail)+`  - id: line
    use: text/compose
    uses: [detail.answers]
    provides: [line]
    with: { template: "{{ record['detail.answers'] }}" }
`)
	h.mustRun("run", "asks.yaml")

	if n := h.queryInt(`SELECT count(*) FROM field_values WHERE field = 'ask.answers'`); n != 0 {
		t.Errorf("ask.answers rows = %d, want 0", n)
	}
	if n := h.queryInt(`SELECT count(*) FROM field_values WHERE field = 'detail.answers' AND source = 'fixture/ask@1'`); n != 3 {
		t.Errorf("detail.answers rows from fixture/ask@1 = %d, want 3", n)
	}
	if n := h.queryInt(`SELECT count(*) FROM field_values WHERE field = 'ask.note'`); n != 3 {
		t.Errorf("ask.note rows = %d, want 3", n)
	}
	if n := h.queryInt(`SELECT count(*) FROM payloads WHERE adapter LIKE 'fixture/ask%' AND body LIKE '%"answer"%'`); n != 3 {
		t.Errorf("payloads kept = %d, want 3", n)
	}
	if got := h.queryStrings(`SELECT DISTINCT value FROM current_values WHERE field = 'asks.line'`); len(got) != 1 || got[0] != "detailed" {
		t.Errorf("asks.line = %v, want [detailed]", got)
	}
}

// TestAsValidatesUnderTheAdaptersNames: an answer outside the manifest's
// enum fails the record although the field is stored under another name.
func TestAsValidatesUnderTheAdaptersNames(t *testing.T) {
	srv := newAskServer(t, false)
	h := newAskHarness(t)
	h.write("asks.yaml", askHead+askStep("detail", "neither", srv.URL, asDetail))
	res := h.run("run", "asks.yaml")
	contains(t, res.stderr, "detail: 3 in, 0 out, 0 cached, 0 filtered, 3 failed", "an answer the manifest refuses")
	if n := h.queryInt(`SELECT count(*) FROM field_values WHERE source = 'fixture/ask@1'`); n != 0 {
		t.Errorf("rows written = %d, want 0", n)
	}
}

// TestAddingAsPaysAgain: an answer stored without `as:` does not count for
// the step once it has one, and changing the map is another case again.
func TestAddingAsPaysAgain(t *testing.T) {
	srv := newAskServer(t, false)
	h := newAskHarness(t)
	for i, as := range []string{"", asDetail, "    as: { ask.answers: other.answers }\n", asDetail, ""} {
		h.write("asks.yaml", askHead+askStep("ask", "detailed", srv.URL, as))
		h.mustRun("run", "asks.yaml")
		want := []int{3, 6, 9, 9, 9}[i]
		if got := srv.count("detailed"); got != want {
			t.Fatalf("calls after run %d (%q) = %d, want %d", i+1, as, got, want)
		}
	}
}

func TestPlanPrintsTheAdaptersNameBesideARenamedField(t *testing.T) {
	h := newAskHarness(t)
	h.write("asks.yaml", askHead+askStep("detail", "detailed", "http://127.0.0.1:1", asDetail))
	res := h.mustRun("plan", "asks.yaml")
	contains(t, res.stderr, "provides:  ask.note, detail.answers (adapter's ask.answers)", "the plan")
}

// TestAsPlanErrors: every refusal exits 2, names the step, and says what to
// do instead.
func TestAsPlanErrors(t *testing.T) {
	h := newAskHarness(t)
	h.writeBindingDir("fixture-plain", strings.NewReplacer("fixture/ask", "fixture/plain", "    ask.answers: { type: string, enum: [screened, detailed] }\n    ask.note: { type: string }",
		"    headline: { type: string }", "    ask.answers: answer\n    ask.note: note", "    headline: answer").Replace(askBinding), "", nil)
	ask := func(as string) string { return askStep("detail", "detailed", "http://127.0.0.1:1", "    as: "+as+"\n") }
	steps := func(s string) string { return askHead + s }

	for _, tc := range []struct {
		name, yaml, step string
		want             []string
	}{
		{"canonical key", steps(ask("{ title: detail.title }")), "detail", []string{`"title"`, "leave it out"}},
		{"canonical value", steps(ask("{ ask.answers: title }")), "detail", []string{`"title"`, "detail.title"}},
		{"bare value", steps(ask("{ ask.answers: verdict }")), "detail", []string{`"verdict"`, "detail.verdict"}},
		{"empty value", steps(ask("{ ask.answers: }")), "detail", []string{"ask.answers", "detail.answers"}},
		{"unknown key", steps(ask("{ ask.anwsers: detail.answers }")), "detail", []string{`"ask.anwsers"`, "ask.answers, ask.note"}},
		{"value is another output", steps(ask("{ ask.answers: ask.note }")), "detail", []string{`"ask.note"`, "another output", "choose another name"}},
		{"two keys, one value", steps(ask("{ ask.answers: detail.x, ask.note: detail.x }")), "detail", []string{`"detail.x"`, "another output", "choose another name"}},
		{"nothing namespaced", steps(strings.Replace(ask("{ ask.answers: detail.answers }"), "fixture/ask", "fixture/plain", 1)), "detail", []string{"no vendor-namespaced field", "drop as:"}},
		{"ai", steps("  - id: score\n    use: ai/compose\n    provides: [grade]\n    as: { ai.x: detail.x }\n    with: { template: Grade it. }\n"), "score", []string{"ai/compose", "provides:"}},
		{"text", steps("  - id: line\n    use: text/compose\n    uses: [email]\n    provides: [line]\n    as: { a.x: detail.x }\n    with: { template: hello }\n"), "line", []string{"text/compose", "provides:"}},
		{"human", steps("  - id: check\n    use: human/filter\n    uses: [email]\n    as: { a.x: detail.x }\n"), "check", []string{"human/filter", "provides:"}},
		{"sql/transform", steps("  - id: up\n    use: sql/transform\n    as: { sql.x: detail.x }\n    with: { provides: [sql.x], query: \"SELECT identity_id, value AS \\\"sql.x\\\" FROM current_values\" }\n"), "up", []string{"sql/transform", "with: {provides: [...]}"}},
		{"sql/filter", steps("  - id: keep\n    use: sql/filter\n    as: { sql.x: detail.x }\n    with: { query: SELECT identity_id FROM current_values }\n"), "keep", []string{"sql/filter", "drop as:"}},
		{"sql/traverse", steps("  - id: hop\n    use: sql/traverse\n    as: { sql.x: detail.x }\n    with: { entity_type: company, query: \"SELECT to_id AS identity_id, from_id AS parent_id FROM relations\" }\n"), "hop", []string{"sql/traverse", "sql/transform"}},
		{"http/enrich", steps("  - id: page\n    use: http/enrich\n    as: { web.page: detail.page }\n    with: { url: \"https://{{record.company_domain}}\", field: web.page, freshness_days: 7 }\n"), "page", []string{"http/enrich", "with: {field: <name>}"}},
		{"traverse", steps("  - id: posts\n    use: mock/posts\n    as: { a.x: detail.x }\n"), "posts", []string{"mock/posts", "sql/transform"}},
		{"deliver", steps("  - id: send\n    use: mock/deliver\n    as: { a.x: detail.x }\n"), "send", []string{"mock/deliver", "variables:"}},
		{"group/deliver", steps("  - id: park\n    use: group/deliver\n    as: { a.x: detail.x }\n    with: { group: parked }\n"), "park", []string{"group/deliver", "variables:"}},
		{"source", strings.Replace(steps(""), "steps:\n", "  as: { csv.x: detail.x }\n", 1), "source", []string{"source", "sql/transform"}},
		{"group source", "name: g\nsource:\n  group: warm\n  as: { a.x: detail.x }\n", "source", []string{"source", "sql/transform"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.write("bad.yaml", tc.yaml)
			res := h.run("plan", "bad.yaml")
			if res.code != 2 {
				t.Fatalf("exit = %d, want 2\nstderr:\n%s", res.code, res.stderr)
			}
			line := ""
			for _, l := range strings.Split(res.stderr, "\n") {
				if strings.Contains(l, `step "`+tc.step+`"`) && strings.Contains(l, "as:") {
					line = l
				}
			}
			if line == "" {
				t.Fatalf("no as: problem naming step %q in:\n%s", tc.step, res.stderr)
			}
			for _, w := range tc.want {
				contains(t, line, w, "the refusal")
			}
		})
	}
}

// TestReadingTheAdaptersNameAfterAMappedStep: only the mapped step provides
// the field, so its adapter's name is not available, and plan says what the
// step writes instead.
func TestReadingTheAdaptersNameAfterAMappedStep(t *testing.T) {
	h := newAskHarness(t)
	reader := func(field string) string {
		return askHead + askStep("detail", "detailed", "http://127.0.0.1:1", asDetail) + `  - id: line
    use: text/compose
    uses: [` + field + `]
    provides: [line]
    with: { template: hello }
`
	}
	h.write("asks.yaml", reader("detail.answers"))
	h.mustRun("plan", "asks.yaml")

	h.write("asks.yaml", reader("ask.answers"))
	res := h.run("plan", "asks.yaml")
	if res.code != 2 {
		t.Fatalf("exit = %d, want 2\nstderr:\n%s", res.code, res.stderr)
	}
	contains(t, res.stderr, `step "line": needs ask.answers, which no earlier step provides`, "the plan error")
	contains(t, res.stderr, `step "detail" writes ask.answers as detail.answers`, "the plan error")
}

// TestFrozenPipelineKeepsAs: bare freeze and a bundle both keep the key, and
// the bundle simulates with the mapped name.
func TestFrozenPipelineKeepsAs(t *testing.T) {
	srv := newAskServer(t, false)
	h := newAskHarness(t)
	h.write("asks.yaml", askHead+askStep("detail", "detailed", srv.URL, asDetail)+`  - id: line
    use: text/compose
    uses: [detail.answers]
    provides: [line]
    with: { template: "{{ record['detail.answers'] }}" }
`)
	h.mustRun("run", "asks.yaml")
	contains(t, h.mustRun("freeze", "last").stdout, "ask.answers: detail.answers", "the frozen YAML")

	b := newHarness(t)
	b.write("people.csv", peopleCSV)
	dir := filepath.Join(b.work, "bundle")
	h.mustRun("freeze", "last", "--bundle", dir)
	raw, err := os.ReadFile(filepath.Join(dir, "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(raw), "ask.answers: detail.answers", "the bundle's pipeline.yaml")
	contains(t, b.mustRun("plan", "bundle").stderr, "detail.answers (adapter's ask.answers)", "the bundle's plan")
}

// TestSimulateAndDryRunUseTheMappedName: a rehearsal reads and writes what
// the armed run would.
func TestSimulateAndDryRunUseTheMappedName(t *testing.T) {
	srv := newAskServer(t, false)
	h := newAskHarness(t)
	h.write("asks.yaml", askHead+askStep("detail", "detailed", srv.URL, asDetail)+`  - id: send
    use: mock/deliver
    variables: { answer: detail.answers }
`)
	for _, flag := range []string{"--simulate", "--dry-run"} {
		res := h.mustRun("run", "asks.yaml", flag)
		contains(t, res.stderr, "detail: 3 in, 3 out", flag)
		contains(t, res.stderr, map[string]string{"--simulate": "screened", "--dry-run": "detailed"}[flag], flag+" resolved variables")
	}
}
