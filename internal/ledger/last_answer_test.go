package ledger

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestLastAnswerBySource: a value answers for the `as:` its step claimed the
// record under (ADR-070). A value with no run, no claim, or a claim that
// carries no map, which is everything an earlier version wrote, answers for
// a step without one.
func TestLastAnswerBySource(t *testing.T) {
	ctx := context.Background()
	const source = "fixture/ask@1"
	detail := map[string]string{"ask.answers": "detail.answers"}
	other := map[string]string{"ask.answers": "other.answers"}

	type step struct {
		as    map[string]string
		claim bool
		run   string
		field string
	}
	for _, tc := range []struct {
		name                 string
		steps                []step
		none, detail, others bool
	}{
		{"nothing written", nil, false, false, false},
		{"an import with no run", []step{{field: "ask.answers"}}, true, false, false},
		{"a run with no claim", []step{{run: "r1", field: "ask.answers"}}, true, false, false},
		{"a claim with no map", []step{{run: "r1", claim: true, field: "ask.answers"}}, true, false, false},
		{"a mapped claim", []step{{run: "r1", claim: true, as: detail, field: "detail.answers"}}, false, true, false},
		// An unmapped field keeps the adapter's name and is still the mapped
		// step's answer.
		{"a mapped step's unmapped field", []step{{run: "r1", claim: true, as: detail, field: "ask.note"}}, false, true, false},
		{"both in one run", []step{{run: "r1", claim: true, field: "ask.answers"}, {run: "r1", claim: true, as: detail, field: "detail.answers"}}, true, true, false},
		{"both in one run, mapped first", []step{{run: "r1", claim: true, as: detail, field: "detail.answers"}, {run: "r1", claim: true, field: "ask.answers"}}, true, true, false},
		{"in different runs", []step{{run: "r1", claim: true, field: "ask.answers"}, {run: "r2", claim: true, as: other, field: "other.answers"}}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ident, err := l.EnsureIdentity(ctx, "person", "a@example.com", Provenance{})
			if err != nil {
				t.Fatal(err)
			}
			runs := map[string]string{}
			for i, s := range tc.steps {
				prov := Provenance{}
				if s.run != "" {
					if runs[s.run] == "" {
						run, err := l.CreateRun(ctx, "asks", map[string]any{}, false)
						if err != nil {
							t.Fatal(err)
						}
						runs[s.run] = run.ID
					}
					prov = Provenance{RunID: runs[s.run], StepID: string(rune('a' + i))}
				}
				if s.claim {
					if err := l.LogClaim(ctx, prov, ident.ID, s.as); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := l.WriteFieldMap(ctx, ident.ID, source, prov, map[string]any{s.field: "x"}, nil); err != nil {
					t.Fatal(err)
				}
			}
			for _, q := range []struct {
				as   map[string]string
				want bool
			}{{nil, tc.none}, {detail, tc.detail}, {other, tc.others}} {
				at, ok, err := l.LastAnswerBySource(ctx, ident.ID, source, q.as)
				if err != nil {
					t.Fatal(err)
				}
				if ok != q.want {
					t.Errorf("LastAnswerBySource(as %v) found = %v, want %v", q.as, ok, q.want)
				}
				if ok && time.Since(at) > time.Minute {
					t.Errorf("LastAnswerBySource(as %v) = %v, want about now", q.as, at)
				}
			}
			if _, ok, _ := l.LastAnswerBySource(ctx, ident.ID, "someone/else@1", nil); ok {
				t.Error("another adapter's answer counted")
			}
		})
	}
}
