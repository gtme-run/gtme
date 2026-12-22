package planner

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gtme-run/gtme/internal/adapters"
	"github.com/gtme-run/gtme/internal/pipeline"
)

func TestBuildLineageMultiPipelineTraverseCopiesAndMightRead(t *testing.T) {
	// Plan 1: company csv/source -> sql/transform (typesafe.state) -> typesafe/ask ->
	// sql/transform (acct.points, acct.thin) -> sql/filter -> group "stage1"
	p1 := &Plan{
		Pipeline:  &pipeline.Pipeline{Name: "stage1", Version: 1, Group: "stage1-accounts"},
		FinalType: "company",
		Steps: []Step{
			{
				ID:         "source",
				Use:        "csv/source",
				Role:       adapters.RoleSource,
				IsSource:   true,
				EntityType: "company",
				Provides:   []string{"company_name", "company_domain"},
			},
			{
				ID:         "jev-state",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "company",
				Required:   []string{"company_domain", "company_name"},
				Provides:   []string{"typesafe.state"},
				Query: `
					SELECT r.identity_id,
					       json_object('name', nm.value, 'website', r.value) AS "typesafe.state"
					FROM current_values r
					LEFT JOIN current_values nm ON nm.identity_id = r.identity_id AND nm.field = 'company_name'
					WHERE r.field = 'company_domain'`,
			},
			{
				ID:         "ask",
				Use:        "typesafe/ask",
				Role:       adapters.RoleEnrich,
				EntityType: "company",
				Required:   []string{"typesafe.state"},
				Provides:   []string{"typesafe.answers", "typesafe.model"},
				Config: map[string]any{
					"questions": map[string]any{
						"k1":      map[string]any{"type": "noul", "instructions": "Knockout 1?"},
						"unused_q": map[string]any{"type": "noul", "instructions": "Never read?"},
					},
				},
			},
			{
				ID:         "score",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "company",
				Required:   []string{"typesafe.answers"},
				Provides:   []string{"acct.points", "acct.thin"},
				Query: `
					WITH a AS (
						SELECT identity_id, value AS j FROM current_values WHERE field = 'typesafe.answers'
					)
					SELECT identity_id,
					       coalesce(json_extract(j, '$.k1.noul') >= 0.5, 0) AS "acct.points",
					       1 AS "acct.thin"
					FROM a`,
			},
		},
	}

	// Plan 2: group source "stage1-accounts" -> sql/traverse (company -> person) ->
	// person-state -> ask -> keep (copy to jev.people_answers) ->
	// profile-state -> ask-profile -> keep-profile (copy to jev.profile_answers) ->
	// sql/traverse (person -> company) -> people-rollup -> people-filter (LIKE + reason-only) -> score
	p2 := &Plan{
		Pipeline:  &pipeline.Pipeline{Name: "stage2", Version: 1, Group: "stage2-accounts"},
		FinalType: "company",
		Steps: []Step{
			{
				ID:            "source",
				Use:           "group:stage1-accounts",
				Role:          adapters.RoleSource,
				IsSource:      true,
				IsGroupSource: true,
				SourceGroup:   "stage1-accounts",
				EntityType:    "company",
				Segment:       0,
			},
			{
				ID:         "to-people",
				Use:        SQLTraverseID,
				Role:       adapters.RoleTraverse,
				IsSQL:      true,
				IsTraverse: true,
				From:       "company",
				EntityType: "person",
				Segment:    1,
				Query: `
					SELECT r.from_id AS identity_id, r.to_id AS parent_id
					FROM relations r WHERE r.relation = 'works_at'`,
			},
			{
				ID:         "person-state",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "person",
				Segment:    1,
				Provides:   []string{"typesafe.state"},
				Query: `
					SELECT r.from_id AS identity_id, json_object('company', cn.value) AS "typesafe.state"
					FROM relations r
					LEFT JOIN current_values cn ON cn.identity_id = r.to_id AND cn.field = 'company_name'
					WHERE r.relation = 'works_at'`,
			},
			{
				ID:         "ask",
				Use:        "typesafe/ask",
				Role:       adapters.RoleEnrich,
				EntityType: "person",
				Segment:    1,
				Required:   []string{"typesafe.state"},
				Provides:   []string{"typesafe.answers"},
				Config: map[string]any{
					"questions": map[string]any{
						"data_person": map[string]any{"type": "noul", "instructions": "Main job reporting?"},
						"roster":      map[string]any{"type": "noul", "instructions": "On roster?"},
					},
				},
			},
			{
				ID:         "keep",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "person",
				Segment:    1,
				Provides:   []string{"jev.people_answers", "jev.person_card"},
				Query: `
					SELECT a.identity_id,
					       json(a.value) AS "jev.people_answers",
					       json(s.value) AS "jev.person_card"
					FROM current_values a
					JOIN current_values s ON s.identity_id = a.identity_id AND s.field = 'typesafe.state'
					WHERE a.field = 'typesafe.answers' AND json_extract(a.value, '$.roster') IS NOT NULL`,
			},
			{
				ID:         "profile-state",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "person",
				Segment:    1,
				Required:   []string{"jev.person_card"},
				Provides:   []string{"typesafe.state"},
				Query: `
					SELECT c.identity_id, json(c.value) AS "typesafe.state"
					FROM current_values c WHERE c.field = 'jev.person_card'`,
			},
			{
				ID:         "ask-profile",
				Use:        "typesafe/ask",
				Role:       adapters.RoleEnrich,
				EntityType: "person",
				Segment:    1,
				Required:   []string{"typesafe.state"},
				Provides:   []string{"typesafe.answers"},
				Config: map[string]any{
					"questions": map[string]any{
						"data_person": map[string]any{"type": "noul", "instructions": "Main job reporting (profile)?"},
					},
				},
			},
			{
				ID:         "keep-profile",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "person",
				Segment:    1,
				Provides:   []string{"jev.profile_answers"},
				Query: `
					SELECT a.identity_id, json(a.value) AS "jev.profile_answers"
					FROM current_values a
					WHERE a.field = 'typesafe.answers'`,
			},
			{
				ID:         "to-company",
				Use:        SQLTraverseID,
				Role:       adapters.RoleTraverse,
				IsSQL:      true,
				IsTraverse: true,
				From:       "person",
				EntityType: "company",
				Segment:    2,
				Query:      `SELECT r.to_id AS identity_id, r.from_id AS parent_id FROM relations r WHERE r.relation = 'works_at'`,
			},
			{
				ID:         "people-rollup",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "company",
				Segment:    2,
				Provides:   []string{"acct.data_people", "acct.data_workers", "acct.ops_buyer", "acct.roster_read"},
				Query: `
					WITH pc AS (
						SELECT r.to_id AS company,
						       CASE WHEN pa.value IS NOT NULL THEN pa.value ELSE ans.value END AS j
						FROM relations r
						JOIN current_values ans ON ans.identity_id = r.from_id AND ans.field = 'jev.people_answers'
						LEFT JOIN current_values pa ON pa.identity_id = r.from_id AND pa.field = 'jev.profile_answers'
						WHERE r.relation = 'works_at'
					)
					SELECT company AS identity_id,
					       sum(json_extract(j, '$.data_person.noul') >= 0.5) AS "acct.data_people",
					       0 AS "acct.data_workers",
					       0 AS "acct.ops_buyer",
					       count(*) AS "acct.roster_read"
					FROM pc GROUP BY company`,
			},
			{
				ID:         "people-filter",
				Use:        SQLFilterID,
				Role:       adapters.RoleFilter,
				IsSQL:      true,
				EntityType: "company",
				Segment:    2,
				Required:   []string{"acct.data_people", "acct.data_workers"},
				Query: `
					WITH v AS (
						SELECT r.identity_id,
						       max(CASE WHEN f.field = 'acct.data_people' THEN f.value END) AS dp,
						       max(CASE WHEN f.field = 'acct.data_workers' THEN f.value END) AS dw
						FROM current_values r
						JOIN current_values f ON f.identity_id = r.identity_id AND f.field LIKE 'acct.%'
						WHERE r.field = 'company_domain'
						GROUP BY r.identity_id
					)
					SELECT identity_id,
					       dp < 2 AS pass,
					       'workers=' || coalesce(dw, 0) AS reason
					FROM v`,
			},
			{
				ID:         "score",
				Use:        SQLTransformID,
				Role:       adapters.RoleEnrich,
				IsSQL:      true,
				EntityType: "company",
				Segment:    2,
				Required:   []string{"acct.data_workers", "acct.ops_buyer"},
				Provides:   []string{"acct.total_points"},
				Query: `
					WITH v AS (
						SELECT r.identity_id,
						       max(CASE WHEN f.field = 'acct.points' THEN f.value END) AS p1,
						       max(CASE WHEN f.field = 'acct.data_workers' THEN f.value END) AS dw,
						       max(CASE WHEN f.field = 'acct.ops_buyer' THEN f.value END) AS ops
						FROM current_values r
						JOIN current_values f ON f.identity_id = r.identity_id AND f.field LIKE 'acct.%'
						WHERE r.field = 'company_domain'
						GROUP BY r.identity_id
					)
					SELECT identity_id, coalesce(p1, 0) + coalesce(dw, 0) + coalesce(ops, 0) AS "acct.total_points" FROM v`,
			},
		},
	}

	g := BuildLineage([]*Plan{p1, p2}, []string{"stage1.yaml", "stage2.yaml"})

	// 1. Check unused pipeline fields: acct.thin, acct.roster_read, acct.total_points
	unusedPipeline := map[string]UnusedItem{}
	for _, u := range g.Unused.PipelineFields {
		unusedPipeline[u.Name] = u
	}
	for _, want := range []string{"acct.thin", "acct.roster_read", "acct.total_points"} {
		if _, ok := unusedPipeline[want]; !ok {
			t.Errorf("expected unused pipeline field %q; got %v", want, unusedPipeline)
		}
	}
	if len(unusedPipeline["acct.thin"].MightReadBy) == 0 {
		t.Errorf("expected acct.thin to record might-read from LIKE 'acct.%%'")
	}

	// 2. Check unused questions: unused_q and roster (roster only had a guard check in keep!)
	unusedQ := map[string]bool{}
	for _, q := range g.Unused.Questions {
		unusedQ[q.Name] = true
	}
	if !unusedQ["unused_q"] {
		t.Errorf("expected unused_q to be reported unused, got %v", unusedQ)
	}
	if unusedQ["data_person"] {
		t.Errorf("data_person should be marked used via jev.people_answers and jev.profile_answers")
	}

	// 3. Check acct.data_workers reason-only on people-filter + normal read on score
	trDW := g.Trace("acct.data_workers", true)
	if len(trDW.Matches) != 1 {
		t.Fatalf("expected 1 match for acct.data_workers, got %d", len(trDW.Matches))
	}
	sawFilterReasonOnly := false
	sawScore := false
	for _, r := range trDW.Matches[0].DirectReaders {
		if r.Target == "stage2/people-filter" && r.Usage == "reason-only" {
			sawFilterReasonOnly = true
		}
		if r.Target == "stage2/score" && r.Confidence != "might-read" {
			sawScore = true
		}
	}
	if !sawFilterReasonOnly || !sawScore {
		t.Errorf("acct.data_workers readers wrong: filterReasonOnly=%v score=%v readers=%+v",
			sawFilterReasonOnly, sawScore, trDW.Matches[0].DirectReaders)
	}

	// 4. Check causal ordering: stage2/ask:data_person must NOT trace upstream to profile-state
	trAsk := g.Trace("ask:data_person", true)
	if len(trAsk.Matches) != 1 {
		t.Fatalf("expected 1 match for ask:data_person, got %d", len(trAsk.Matches))
	}
	for _, ue := range trAsk.Matches[0].UpstreamEdges {
		if ue.Source == "stage2/profile-state" || ue.Target == "stage2/profile-state" {
			t.Errorf("causal violation: first-read ask:data_person traced upstream to later step profile-state: %+v", ue)
		}
	}

	// 5. Check formatters (JSON, HTML, Unused, Trace)
	var jbuf bytes.Buffer
	if err := WriteLineageJSON(&jbuf, g); err != nil {
		t.Fatalf("WriteLineageJSON: %v", err)
	}
	var decoded LineageGraph
	if err := json.Unmarshal(jbuf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid lineage JSON: %v", err)
	}
	if len(decoded.Pipelines) != 2 {
		t.Errorf("decoded pipelines = %d, want 2", len(decoded.Pipelines))
	}

	var hbuf bytes.Buffer
	if err := WriteLineageHTML(&hbuf, g); err != nil {
		t.Fatalf("WriteLineageHTML: %v", err)
	}
	htmlStr := hbuf.String()
	if !strings.Contains(htmlStr, `<script id="lineage-data" type="application/json">`) {
		t.Errorf("HTML missing lineage-data script tag")
	}
	if strings.Contains(htmlStr, "__LINEAGE_JSON__") {
		t.Errorf("HTML placeholder was not substituted")
	}

	var ubuf, tbuf bytes.Buffer
	WriteUnused(&ubuf, g)
	if !strings.Contains(ubuf.String(), "acct.thin") {
		t.Errorf("WriteUnused missing acct.thin:\n%s", ubuf.String())
	}
	WriteTrace(&tbuf, g, "acct.data_workers")
	if !strings.Contains(tbuf.String(), "reason-only") {
		t.Errorf("WriteTrace missing reason-only:\n%s", tbuf.String())
	}
}
