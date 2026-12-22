package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gtme-run/gtme/internal/planner"
)

func TestPlanMultiPipelineLineageInterfaces(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ledger.db")
	t.Setenv("GTME_LEDGER", dbPath)

	if code, _, stderr := runCLI(t, "init"); code != ExitOK {
		t.Fatalf("init failed: %d %s", code, stderr)
	}

	csvPath := filepath.Join(dir, "accounts.csv")
	if err := os.WriteFile(csvPath, []byte("company_name,company_domain\nAcme,acme.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1Path := filepath.Join(dir, "stage1.yaml")
	p1YAML := `name: stage1
version: 1
source:
  id: source
  use: csv/source
  with:
    entity_type: company
    path: ` + csvPath + `
    columns:
      company_name: company_name
      company_domain: company_domain
steps:
  - id: score
    use: sql/transform
    with:
      uses: [company_domain]
      provides: [acct.points, acct.thin]
      query: |
        SELECT identity_id, 1 AS "acct.points", 0 AS "acct.thin"
        FROM current_values WHERE field = 'company_domain'
group: stage1-qualified
`
	if err := os.WriteFile(p1Path, []byte(p1YAML), 0o644); err != nil {
		t.Fatal(err)
	}

	p2Path := filepath.Join(dir, "stage2.yaml")
	p2YAML := `name: stage2
version: 1
source:
  group: stage1-qualified
steps:
  - id: gate
    use: sql/filter
    with:
      uses: [acct.points]
      query: |
        SELECT identity_id, value >= 1 AS pass, 'pts=' || value AS reason
        FROM current_values WHERE field = 'acct.points'
group: stage2-final
`
	if err := os.WriteFile(p2Path, []byte(p2YAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. --unused
	code, stdout, stderr := runCLI(t, "plan", p1Path, p2Path, "--unused")
	if code != ExitOK {
		t.Fatalf("--unused exit=%d stderr=%s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("--unused wrote to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "acct.thin") {
		t.Errorf("--unused missing acct.thin:\n%s", stderr)
	}
	if strings.Contains(stderr, "- acct.points ") {
		t.Errorf("acct.points is read by stage2/gate and must not be unused:\n%s", stderr)
	}

	// 2. --trace
	code, stdout, stderr = runCLI(t, "plan", p1Path, p2Path, "--trace", "acct.points")
	if code != ExitOK {
		t.Fatalf("--trace exit=%d stderr=%s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("--trace wrote to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "stage1/score") || !strings.Contains(stderr, "stage2/gate") {
		t.Errorf("--trace missing writer or reader:\n%s", stderr)
	}

	// 3. --lineage-json (stdout must be valid JSON)
	code, stdout, stderr = runCLI(t, "plan", p1Path, p2Path, "--lineage-json")
	if code != ExitOK {
		t.Fatalf("--lineage-json exit=%d stderr=%s", code, stderr)
	}
	var g planner.LineageGraph
	if err := json.Unmarshal([]byte(stdout), &g); err != nil {
		t.Fatalf("invalid --lineage-json output: %v\n%s", err, stdout)
	}
	if len(g.Pipelines) != 2 {
		t.Errorf("pipelines = %d, want 2", len(g.Pipelines))
	}

	// 4. --html + --open (stub openBrowser)
	var openedPath string
	prevOpen := openBrowser
	openBrowser = func(path string) error {
		openedPath = path
		return nil
	}
	t.Cleanup(func() { openBrowser = prevOpen })

	htmlOut := filepath.Join(dir, "out", "lineage.html")
	code, stdout, stderr = runCLI(t, "plan", p1Path, p2Path, "--html", htmlOut, "--open")
	if code != ExitOK {
		t.Fatalf("--html --open exit=%d stderr=%s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("--html PATH wrote to stdout: %q", stdout)
	}
	if openedPath != htmlOut {
		t.Errorf("openBrowser called with %q, want %q", openedPath, htmlOut)
	}
	rawHTML, err := os.ReadFile(htmlOut)
	if err != nil {
		t.Fatalf("reading generated HTML: %v", err)
	}
	if !strings.Contains(string(rawHTML), "stage1-qualified") {
		t.Errorf("generated HTML missing stage1-qualified group")
	}

	// 5. Flag validation errors
	if code, _, _ := runCLI(t, "plan", p1Path, "--open"); code != ExitValidation {
		t.Errorf("--open without --html exit=%d, want %d", code, ExitValidation)
	}
	if code, _, _ := runCLI(t, "plan", p1Path, "--html", "-", "--open"); code != ExitValidation {
		t.Errorf("--html - --open exit=%d, want %d", code, ExitValidation)
	}
	if code, _, _ := runCLI(t, "plan", p1Path, "--html", "-", "--lineage-json"); code != ExitValidation {
		t.Errorf("--html - --lineage-json exit=%d, want %d", code, ExitValidation)
	}
}
