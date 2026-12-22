package planner

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/gtme-run/gtme/internal/adapters"
	"github.com/gtme-run/gtme/internal/pipeline"
)

// LineageGraph is the resolved field- and question-level DAG across one or
// more composed gtme plans. It carries no runtime state and performs no
// network calls; its JSON form is the shared contract for --lineage-json,
// --html, --unused, and --trace.
type LineageGraph struct {
	Pipelines []LineagePipeline `json:"pipelines"`
	Steps     []LineageStep     `json:"steps"`
	Nodes     []LineageNode     `json:"nodes"`
	Edges     []LineageEdge     `json:"edges"`
	Unused    UnusedReport      `json:"unused"`
}

// LineagePipeline summarizes one pipeline in execution order.
type LineagePipeline struct {
	Name        string   `json:"name"`
	Version     int      `json:"version"`
	Path        string   `json:"path"`
	SourceGroup string   `json:"source_group"`
	TargetGroup string   `json:"target_group"`
	StepIDs     []string `json:"step_ids"`
	EntityTypes []string `json:"entity_types"`
}

// LineageStep is one step node in the lineage graph. Stats is reserved for
// optional runtime ledger overlays (omitted at plan time).
type LineageStep struct {
	ID             string   `json:"id"`
	Pipeline       string   `json:"pipeline"`
	StepID         string   `json:"step_id"`
	Use            string   `json:"use"`
	Role           string   `json:"role"`
	Executor       string   `json:"executor"`
	EntityType     string   `json:"entity_type"`
	FromEntityType string   `json:"from_entity_type"`
	Relation       string   `json:"relation"`
	Leg            int      `json:"leg"`
	Order          int      `json:"order"`
	CostLabel      string   `json:"cost_label"`
	CacheLabel     string   `json:"cache_label"`
	When           string   `json:"when"`
	Require        []string `json:"require"`
	Exclude        []string `json:"exclude"`
	SourceGroup    string   `json:"source_group"`
	TargetGroup    string   `json:"target_group"`
	Once           bool     `json:"once"`
	Limit          *int     `json:"limit"`
	Query          string   `json:"query"`
	Questions      []string `json:"questions"`
	CrossRecord    bool     `json:"cross_record"`
	Summary        string   `json:"summary"`
	Stats          any      `json:"stats,omitempty"`
}

// LineageNode is a field, typesafe/ask question, or group in the ledger.
// Stats is reserved for optional runtime fill-rate overlays (omitted at plan time).
type LineageNode struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	Kind                 string   `json:"kind"`        // "field" | "question" | "group"
	EntityType           string   `json:"entity_type"` // "company" | "person" | ...
	OriginKind           string   `json:"origin_kind"` // "pipeline" | "vendor" | "source" | "external" | "group"
	AskStep              string   `json:"ask_step"`
	QuestionType         string   `json:"question_type"`
	QuestionInstructions string   `json:"question_instructions"`
	ContainerField       string   `json:"container_field"`
	Aliases              []string `json:"aliases"`
	Stats                any      `json:"stats,omitempty"`
}

// LineageEdge connects a step and a field/question/group (or two copied fields).
type LineageEdge struct {
	Source     string `json:"source"`
	Target     string `json:"target"`
	Direction  string `json:"direction"`  // "write" | "read" | "copy" | "group_out" | "group_in" | "gate"
	Confidence string `json:"confidence"` // "declared" | "inferred" | "might-read"
	Detail     string `json:"detail"`
	Usage      string `json:"usage"` // "" | "pass" | "reason-only" | "guard" | "anchor" | "optional-need" | "anyOf-need" | "narrowed-like"
	ViaField   string `json:"via_field"`
	StepOrder  int    `json:"step_order"`
}

// UnusedReport groups written fields and questions with zero downstream
// declared/inferred readers.
type UnusedReport struct {
	PipelineFields []UnusedItem `json:"pipeline_fields"`
	Questions      []UnusedItem `json:"questions"`
	VendorFields   []UnusedItem `json:"vendor_fields"`
}

// UnusedItem describes one unread field or question.
type UnusedItem struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Kind        string           `json:"kind"`
	EntityType  string           `json:"entity_type"`
	OriginKind  string           `json:"origin_kind"`
	AskStep     string           `json:"ask_step"`
	WrittenBy   []string         `json:"written_by"`
	MightReadBy []MightReadEntry `json:"might_read_by"`
}

// MightReadEntry records a SQL LIKE wildcard scan that matches an unread field.
type MightReadEntry struct {
	Step     string `json:"step"`
	Detail   string `json:"detail"`
	Narrowed bool   `json:"narrowed"`
}

// TraceResult is the output of tracing one query forwards and backwards.
type TraceResult struct {
	Query   string       `json:"query"`
	Matches []TraceMatch `json:"matches"`
}

// TraceMatch holds direct and transitive causal lineage for one matched node.
type TraceMatch struct {
	Node            LineageNode `json:"node"`
	DirectWriters   []LineageEdge `json:"direct_writers"`
	DirectReaders   []LineageEdge `json:"direct_readers"`
	UpstreamEdges   []TracedEdge  `json:"upstream_edges"`
	DownstreamEdges []TracedEdge  `json:"downstream_edges"`
}

// TracedEdge is an edge annotated with hop depth during a trace walk.
type TracedEdge struct {
	Depth int `json:"depth"`
	LineageEdge
}

// ---------------------------------------------------------------------------
// Builder
// ---------------------------------------------------------------------------

type writtenRecord struct {
	order      int
	nodeID     string
	entityType string
	fieldName  string
}

type lineageBuilder struct {
	pipelines []LineagePipeline
	steps     []LineageStep
	stepMap   map[string]*LineageStep
	nodes     map[string]*LineageNode
	nodeOrder []string
	edges     []LineageEdge

	groupEntityTypes map[string]string
	containerToAsks  map[string][]string // "entity:field" -> []askStepID
	askQuestions     map[string]map[string]bool
	writtenByOrder   []writtenRecord
	order            int
}

// BuildLineage constructs a field-level lineage graph from one or more
// resolved plans in execution order. paths (optional, parallel to plans) is
// used to populate pipeline file paths and leading YAML step comments.
func BuildLineage(plans []*Plan, paths []string) *LineageGraph {
	b := &lineageBuilder{
		stepMap:          map[string]*LineageStep{},
		nodes:            map[string]*LineageNode{},
		groupEntityTypes: map[string]string{},
		containerToAsks:  map[string][]string{},
		askQuestions:     map[string]map[string]bool{},
	}

	for i, plan := range plans {
		path := ""
		if i < len(paths) {
			path = paths[i]
		}
		b.addPlan(plan, path)
	}

	nodes := make([]LineageNode, 0, len(b.nodeOrder))
	for _, id := range b.nodeOrder {
		nodes = append(nodes, *b.nodes[id])
	}
	g := &LineageGraph{
		Pipelines: b.pipelines,
		Steps:     b.steps,
		Nodes:     nodes,
		Edges:     b.edges,
	}
	g.Unused = g.ComputeUnused()
	return g
}

func (b *lineageBuilder) nextOrder() int {
	b.order++
	return b.order
}

func (b *lineageBuilder) ensureField(name, entityType, originKind string) *LineageNode {
	et := entityType
	if et == "" {
		et = "unknown"
	}
	fid := "field:" + et + ":" + name
	if n, ok := b.nodes[fid]; ok {
		if n.OriginKind == "external" && originKind != "external" {
			n.OriginKind = originKind
		} else if n.OriginKind == "vendor" && originKind == "pipeline" {
			n.OriginKind = originKind
		}
		return n
	}
	n := &LineageNode{
		ID:         fid,
		Name:       name,
		Kind:       "field",
		EntityType: et,
		OriginKind: originKind,
		Aliases:    []string{},
	}
	b.nodes[fid] = n
	b.nodeOrder = append(b.nodeOrder, fid)
	return n
}

func (b *lineageBuilder) ensureGroup(groupName, entityType string) *LineageNode {
	gid := "group:" + groupName
	if n, ok := b.nodes[gid]; ok {
		if entityType != "" && (n.EntityType == "" || n.EntityType == "unknown") {
			n.EntityType = entityType
		}
		return n
	}
	et := entityType
	if et == "" {
		et = b.groupEntityTypes[groupName]
	}
	if et == "" {
		et = "unknown"
	}
	n := &LineageNode{
		ID:         gid,
		Name:       groupName,
		Kind:       "group",
		EntityType: et,
		OriginKind: "group",
		Aliases:    []string{},
	}
	b.nodes[gid] = n
	b.nodeOrder = append(b.nodeOrder, gid)
	return n
}

func (b *lineageBuilder) ensureQuestion(askStep *LineageStep, qname, qtype, instructions string) *LineageNode {
	qid := "q:" + askStep.ID + "/" + qname
	if n, ok := b.nodes[qid]; ok {
		return n
	}
	n := &LineageNode{
		ID:                   qid,
		Name:                 qname,
		Kind:                 "question",
		EntityType:           askStep.EntityType,
		OriginKind:           "pipeline",
		AskStep:              askStep.ID,
		QuestionType:         qtype,
		QuestionInstructions: strings.TrimSpace(instructions),
		ContainerField:       "typesafe.answers",
		Aliases:              []string{},
	}
	b.nodes[qid] = n
	b.nodeOrder = append(b.nodeOrder, qid)
	return n
}

func (b *lineageBuilder) findFieldForRead(name, preferredEntity string) *LineageNode {
	if preferredEntity != "" {
		fid := "field:" + preferredEntity + ":" + name
		if n, ok := b.nodes[fid]; ok {
			return n
		}
	}
	var matches []*LineageNode
	for _, id := range b.nodeOrder {
		n := b.nodes[id]
		if n.Kind == "field" && n.Name == name {
			matches = append(matches, n)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	if len(matches) > 1 {
		for i := len(b.writtenByOrder) - 1; i >= 0; i-- {
			if b.writtenByOrder[i].fieldName == name {
				return b.nodes[b.writtenByOrder[i].nodeID]
			}
		}
		return matches[0]
	}
	return b.ensureField(name, preferredEntity, "external")
}

func (b *lineageBuilder) addEdge(e LineageEdge) {
	for i := range b.edges {
		ex := &b.edges[i]
		if ex.Source == e.Source && ex.Target == e.Target &&
			ex.Direction == e.Direction && ex.Confidence == e.Confidence &&
			ex.ViaField == e.ViaField {
			if e.Detail != "" && !strings.Contains(ex.Detail, e.Detail) {
				if ex.Detail != "" {
					ex.Detail += ", " + e.Detail
				} else {
					ex.Detail = e.Detail
				}
			}
			if e.Usage == "pass" && (ex.Usage == "" || ex.Usage == "reason-only" || ex.Usage == "anchor") {
				ex.Usage = "pass"
			} else if e.Usage == "reason-only" && ex.Usage == "" {
				ex.Usage = "reason-only"
			}
			return
		}
	}
	b.edges = append(b.edges, e)
}

func (b *lineageBuilder) recordWrite(step *LineageStep, fnode *LineageNode, confidence, detail string) {
	b.addEdge(LineageEdge{
		Source:     step.ID,
		Target:     fnode.ID,
		Direction:  "write",
		Confidence: confidence,
		Detail:     detail,
		StepOrder:  step.Order,
	})
	b.writtenByOrder = append(b.writtenByOrder, writtenRecord{
		order:      step.Order,
		nodeID:     fnode.ID,
		entityType: fnode.EntityType,
		fieldName:  fnode.Name,
	})
}

func (b *lineageBuilder) registerStep(s LineageStep) *LineageStep {
	if s.Require == nil {
		s.Require = []string{}
	}
	if s.Exclude == nil {
		s.Exclude = []string{}
	}
	if s.Questions == nil {
		s.Questions = []string{}
	}
	b.steps = append(b.steps, s)
	ptr := &b.steps[len(b.steps)-1]
	b.stepMap[s.ID] = ptr
	return ptr
}

func (b *lineageBuilder) addPlan(p *Plan, path string) {
	pname := p.Pipeline.Name
	comments := extractYAMLStepComments(path)

	pinfo := LineagePipeline{
		Name:        pname,
		Version:     p.Pipeline.Version,
		Path:        path,
		TargetGroup: strings.TrimSpace(p.Pipeline.Group),
		StepIDs:     []string{},
		EntityTypes: []string{},
	}
	addEntityType := func(et string) {
		if et == "" {
			return
		}
		for _, ex := range pinfo.EntityTypes {
			if ex == et {
				return
			}
		}
		pinfo.EntityTypes = append(pinfo.EntityTypes, et)
	}

	var curEntity string
	for i := range p.Steps {
		ps := &p.Steps[i]
		sid := ps.ID
		if sid == "" && ps.IsSource {
			sid = pipeline.DefaultSourceID
		}
		fullID := pname + "/" + sid

		et := ps.EntityType
		if ps.IsGroupSource && et == "" {
			if gET, ok := b.groupEntityTypes[ps.SourceGroup]; ok && gET != "" {
				et = gET
			}
		}
		if et == "" && curEntity != "" {
			et = curEntity
		}
		fromET := ps.From
		if ps.IsTraverse && fromET == "" {
			fromET = curEntity
		}
		curEntity = et
		addEntityType(et)

		role, executor := classifyLineageStep(ps)
		use := ps.Use
		if ps.IsGroupSource {
			use = "group/source"
			pinfo.SourceGroup = ps.SourceGroup
		}

		rel := ""
		if ps.Relation != nil {
			rel = ps.Relation.Name
		}

		var lim *int
		if ps.Limit > 0 {
			v := ps.Limit
			lim = &v
		} else if ps.Config != nil {
			if n := intConfig(ps.Config, "limit"); n > 0 {
				v := n
				lim = &v
			}
		}

		summary := comments[sid]
		if summary == "" && ps.IsGroupSource {
			summary = fmt.Sprintf("Reads members of group '%s'", ps.SourceGroup)
			if ps.Once {
				summary += " (once)"
			}
		} else if summary == "" && ps.IsSource {
			summary = "Ingress via " + use
		}

		snode := b.registerStep(LineageStep{
			ID:             fullID,
			Pipeline:       pname,
			StepID:         sid,
			Use:            use,
			Role:           role,
			Executor:       executor,
			EntityType:     et,
			FromEntityType: fromET,
			Relation:       rel,
			Leg:            ps.Segment,
			Order:          b.nextOrder(),
			CostLabel:      lineageCostLabel(ps),
			CacheLabel:     lineageCacheLabel(ps),
			When:           ps.When,
			Require:        append([]string{}, ps.Require...),
			Exclude:        append([]string{}, ps.Exclude...),
			SourceGroup:    ps.SourceGroup,
			TargetGroup:    ps.TargetGroup,
			Once:           ps.Once,
			Limit:          lim,
			Query:          ps.Query,
			Summary:        summary,
		})
		pinfo.StepIDs = append(pinfo.StepIDs, snode.ID)

		// Source group input
		if ps.IsGroupSource && ps.SourceGroup != "" {
			gnode := b.ensureGroup(ps.SourceGroup, et)
			b.addEdge(LineageEdge{
				Source:     gnode.ID,
				Target:     snode.ID,
				Direction:  "group_in",
				Confidence: "declared",
				Detail:     "source.group",
				StepOrder:  snode.Order,
			})
		}

		// Membership gates
		for _, g := range ps.Require {
			gn := b.ensureGroup(g, "")
			b.addEdge(LineageEdge{Source: gn.ID, Target: snode.ID, Direction: "gate", Confidence: "declared", Detail: "require", StepOrder: snode.Order})
		}
		for _, g := range ps.Exclude {
			gn := b.ensureGroup(g, "")
			b.addEdge(LineageEdge{Source: gn.ID, Target: snode.ID, Direction: "gate", Confidence: "declared", Detail: "exclude", StepOrder: snode.Order})
		}

		b.processStep(snode, ps, fromET)
	}

	// Top-level terminus group
	if tg := strings.TrimSpace(p.Pipeline.Group); tg != "" {
		termET := p.FinalType
		if termET == "" {
			termET = curEntity
		}
		b.groupEntityTypes[tg] = termET
		gnode := b.ensureGroup(tg, termET)
		lastLeg := 0
		if len(p.Steps) > 0 {
			lastLeg = p.Steps[len(p.Steps)-1].Segment
		}
		tnode := b.registerStep(LineageStep{
			ID:          pname + "/__group__",
			Pipeline:    pname,
			StepID:      "→ " + tg,
			Use:         "group/terminus",
			Role:        "deliver",
			Executor:    "group",
			EntityType:  termET,
			Leg:         lastLeg,
			Order:       b.nextOrder(),
			CostLabel:   "$0",
			TargetGroup: tg,
			Summary:     fmt.Sprintf("Adds surviving %s records to group '%s'", termET, tg),
		})
		pinfo.StepIDs = append(pinfo.StepIDs, tnode.ID)
		b.addEdge(LineageEdge{
			Source:     tnode.ID,
			Target:     gnode.ID,
			Direction:  "group_out",
			Confidence: "declared",
			Detail:     "pipeline.group",
			StepOrder:  tnode.Order,
		})
	}

	b.pipelines = append(b.pipelines, pinfo)
}

func (b *lineageBuilder) processStep(snode *LineageStep, ps *Step, fromEntity string) {
	readEntity := snode.EntityType
	if ps.IsTraverse && fromEntity != "" {
		readEntity = fromEntity
	}

	// 1. Source provides (csv/source or vendor source)
	if ps.IsSource && !ps.IsGroupSource {
		origin := "vendor"
		detail := "binding.provides"
		if ps.Use == "csv/source" {
			origin = "source"
			detail = "csv.columns"
		}
		for _, pf := range ps.Provides {
			fn := b.ensureField(pf, snode.EntityType, origin)
			b.recordWrite(snode, fn, "declared", detail)
		}
		return
	}

	// 2. group/deliver output
	if ps.IsGroupDeliver && ps.TargetGroup != "" {
		b.groupEntityTypes[ps.TargetGroup] = snode.EntityType
		gn := b.ensureGroup(ps.TargetGroup, snode.EntityType)
		b.addEdge(LineageEdge{
			Source:     snode.ID,
			Target:     gn.ID,
			Direction:  "group_out",
			Confidence: "declared",
			Detail:     "group/deliver",
			StepOrder:  snode.Order,
		})
	}

	// 3. Declared reads from step config (uses, of, variables, idempotency, render.fields)
	for _, u := range ps.Uses {
		fn := b.findFieldForRead(u, readEntity)
		b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "uses", StepOrder: snode.Order})
	}
	if ps.IsSQL {
		// SQL steps also place their `with.uses` into ps.Needs/ps.Required
		for _, u := range ps.Required {
			fn := b.findFieldForRead(u, readEntity)
			b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "uses", StepOrder: snode.Order})
		}
	}
	if ps.Of != "" {
		fn := b.findFieldForRead(ps.Of, readEntity)
		b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "of", StepOrder: snode.Order})
	}
	if len(ps.Variables) > 0 {
		keys := make([]string, 0, len(ps.Variables))
		for k := range ps.Variables {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fn := b.findFieldForRead(ps.Variables[k], readEntity)
			b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "variables." + k, StepOrder: snode.Order})
		}
	}
	if ps.Idempotency != "" {
		fn := b.findFieldForRead(ps.Idempotency, readEntity)
		b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "idempotency", StepOrder: snode.Order})
	}
	for _, rf := range ps.RenderFields {
		fn := b.findFieldForRead(rf, readEntity)
		b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "render.fields", StepOrder: snode.Order})
	}

	// 4. http/enrich reads & writes
	if ps.Use == "http/enrich" {
		for _, nf := range ps.Needs {
			fn := b.findFieldForRead(nf, readEntity)
			b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "http.url", StepOrder: snode.Order})
		}
		for _, pf := range ps.Provides {
			fn := b.ensureField(pf, snode.EntityType, "pipeline")
			b.recordWrite(snode, fn, "declared", "http.field")
		}
	}

	// 5. Binding / adapter manifest needs & provides (non-SQL, non-http/enrich, non-group/deliver)
	if !ps.IsSQL && !ps.IsGroupDeliver && ps.Use != "http/enrich" {
		reqSet := map[string]bool{}
		for _, f := range ps.Required {
			reqSet[f] = true
		}
		anyOfSet := map[string]bool{}
		for _, br := range ps.NeedsBranches {
			for _, f := range br {
				if !reqSet[f] {
					anyOfSet[f] = true
				}
			}
		}
		// Required
		reqList := sortedKeys(reqSet)
		for _, f := range reqList {
			fn := b.findFieldForRead(f, readEntity)
			b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "binding.needs", StepOrder: snode.Order})
		}
		// AnyOf
		for _, f := range sortedKeys(anyOfSet) {
			fn := b.findFieldForRead(f, readEntity)
			b.addEdge(LineageEdge{Source: fn.ID, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "binding.needs(anyOf)", Usage: "anyOf-need", StepOrder: snode.Order})
		}
		// Optional needs: link only when an upstream step produces that field on readEntity
		for _, f := range ps.Needs {
			if reqSet[f] || anyOfSet[f] {
				continue
			}
			fid := "field:" + readEntity + ":" + f
			if _, exists := b.nodes[fid]; exists {
				b.addEdge(LineageEdge{Source: fid, Target: snode.ID, Direction: "read", Confidence: "declared", Detail: "binding.needs(optional)", Usage: "optional-need", StepOrder: snode.Order})
			}
		}

		// Provides
		origin := "vendor"
		detail := "binding.provides"
		if ps.Participant != "" {
			origin = "pipeline"
			detail = "provides"
		}
		for _, pf := range ps.Provides {
			fn := b.ensureField(pf, snode.EntityType, origin)
			b.recordWrite(snode, fn, "declared", detail)
		}
	}

	// 6. Declared SQL provides
	declaredSQLProvides := map[string]bool{}
	if ps.IsSQL {
		for _, pf := range ps.Provides {
			declaredSQLProvides[pf] = true
			fn := b.ensureField(pf, snode.EntityType, "pipeline")
			b.recordWrite(snode, fn, "declared", "provides")
		}
	}

	// 7. typesafe/ask: treat each question in with.questions as its own node
	if ps.Use == "typesafe/ask" {
		if qs, ok := ps.Config["questions"].(map[string]any); ok {
			key := snode.EntityType + ":typesafe.answers"
			b.containerToAsks[key] = []string{snode.ID}
			if b.askQuestions[snode.ID] == nil {
				b.askQuestions[snode.ID] = map[string]bool{}
			}
			qnames := make([]string, 0, len(qs))
			for qn := range qs {
				qnames = append(qnames, qn)
			}
			sort.Strings(qnames)
			for _, qn := range qnames {
				qtype, qinst := "", ""
				if spec, ok := qs[qn].(map[string]any); ok {
					if v, ok := spec["type"].(string); ok {
						qtype = v
					}
					if v, ok := spec["instructions"].(string); ok {
						qinst = v
					}
				}
				qnode := b.ensureQuestion(snode, qn, qtype, qinst)
				snode.Questions = append(snode.Questions, qn)
				b.askQuestions[snode.ID][qn] = true
				b.addEdge(LineageEdge{
					Source:     snode.ID,
					Target:     qnode.ID,
					Direction:  "write",
					Confidence: "declared",
					Detail:     "typesafe.question",
					StepOrder:  snode.Order,
				})
			}
		}
	}

	// 8. SQL steps: infer reads, LIKE might-reads, writes, copy chains, and JSON question reads
	if ps.IsSQL && strings.TrimSpace(ps.Query) != "" {
		sa := analyzeSQL(ps.Query, snode.Role, snode.EntityType, fromEntity)
		snode.CrossRecord = sa.crossRecord
		if snode.Role == "traverse" && snode.Relation == "" && len(sa.relationsUsed) > 0 {
			snode.Relation = sortedKeys(sa.relationsUsed)[0]
		}

		// Groups read via SQL group_membership
		for _, g := range sortedKeys(sa.groupsRead) {
			gn := b.ensureGroup(g, "")
			b.addEdge(LineageEdge{
				Source:     gn.ID,
				Target:     snode.ID,
				Direction:  "gate",
				Confidence: "inferred",
				Detail:     "sql:group_membership",
				StepOrder:  snode.Order,
			})
		}

		// Exact field reads inferred from SQL
		for _, fname := range sortedKeys(sa.exactReads) {
			pref := readEntity
			if hints := sa.fieldEntityHints[fname]; len(hints) == 1 {
				for h := range hints {
					pref = h
				}
			}
			fn := b.findFieldForRead(fname, pref)
			usage := sa.filterFieldUsage[fname]
			b.addEdge(LineageEdge{
				Source:     fn.ID,
				Target:     snode.ID,
				Direction:  "read",
				Confidence: "inferred",
				Detail:     "sql:field=",
				Usage:      usage,
				StepOrder:  snode.Order,
			})
			if usage == "reason-only" {
				for i := range b.edges {
					e := &b.edges[i]
					if e.Source == fn.ID && e.Target == snode.ID && e.Direction == "read" && e.Confidence == "declared" {
						e.Usage = "reason-only"
					}
				}
			}
		}

		// LIKE patterns -> might-read edges to fields written before this step
		for _, lp := range sa.likePatterns {
			re := sqlLikeToRegex(lp.pattern)
			for _, nid := range b.nodeOrder {
				fn := b.nodes[nid]
				if fn.Kind != "field" || sa.exactReads[fn.Name] {
					continue
				}
				if !re.MatchString(fn.Name) {
					continue
				}
				writtenBefore := false
				for _, wr := range b.writtenByOrder {
					if wr.order < snode.Order && wr.nodeID == fn.ID {
						writtenBefore = true
						break
					}
				}
				if !writtenBefore {
					continue
				}
				detail := fmt.Sprintf("sql:LIKE '%s'", lp.pattern)
				usage := ""
				if lp.narrowed {
					detail += " (narrowed by CASE)"
					usage = "narrowed-like"
				}
				b.addEdge(LineageEdge{
					Source:     fn.ID,
					Target:     snode.ID,
					Direction:  "read",
					Confidence: "might-read",
					Detail:     detail,
					Usage:      usage,
					StepOrder:  snode.Order,
				})
			}
		}

		// Inferred outputs (AS "field.name") not already declared
		for _, outField := range sortedKeys(sa.outputs) {
			fn := b.ensureField(outField, snode.EntityType, "pipeline")
			if !declaredSQLProvides[outField] {
				b.recordWrite(snode, fn, "inferred", "sql:AS")
			}
		}

		// Track copy chains (e.g. typesafe.answers -> jev.people_answers / jev.profile_answers)
		for _, dstField := range sortedMapKeys(sa.copies) {
			dstNode := b.ensureField(dstField, snode.EntityType, "pipeline")
			for _, sf := range sortedKeys(sa.copies[dstField]) {
				srcNode := b.findFieldForRead(sf, snode.EntityType)
				b.addEdge(LineageEdge{
					Source:     srcNode.ID,
					Target:     dstNode.ID,
					Direction:  "copy",
					Confidence: "inferred",
					Detail:     "copied by " + snode.ID,
					StepOrder:  snode.Order,
				})
				srcKey := srcNode.EntityType + ":" + sf
				dstKey := dstNode.EntityType + ":" + dstField
				for _, aid := range b.containerToAsks[srcKey] {
					if !containsStr(b.containerToAsks[dstKey], aid) {
						b.containerToAsks[dstKey] = append(b.containerToAsks[dstKey], aid)
					}
					for qname := range b.askQuestions[aid] {
						qid := "q:" + aid + "/" + qname
						if qn, ok := b.nodes[qid]; ok && !containsStr(qn.Aliases, dstField) {
							qn.Aliases = append(qn.Aliases, dstField)
						}
					}
				}
			}
		}

		// Resolve json_extract reads to question nodes
		for _, jr := range sa.jsonReads {
			var matchedAsks []string
			prefKey := readEntity + ":" + jr.containerField
			if aids, ok := b.containerToAsks[prefKey]; ok && len(aids) > 0 {
				matchedAsks = append(matchedAsks, aids...)
			} else {
				// Fallback across entities (cross-record reads like company reading person's jev.profile_answers)
				suffix := ":" + jr.containerField
				cKeys := make([]string, 0, len(b.containerToAsks))
				for ck := range b.containerToAsks {
					if strings.HasSuffix(ck, suffix) {
						cKeys = append(cKeys, ck)
					}
				}
				sort.Strings(cKeys)
				for _, ck := range cKeys {
					for _, aid := range b.containerToAsks[ck] {
						if !containsStr(matchedAsks, aid) {
							matchedAsks = append(matchedAsks, aid)
						}
					}
				}
			}
			for _, aid := range matchedAsks {
				if b.askQuestions[aid][jr.questionKey] {
					qid := "q:" + aid + "/" + jr.questionKey
					detail := "json:$." + jr.questionKey
					if jr.containerField != "typesafe.answers" {
						detail += " via " + jr.containerField
					}
					b.addEdge(LineageEdge{
						Source:     qid,
						Target:     snode.ID,
						Direction:  "read",
						Confidence: "inferred",
						Detail:     detail,
						Usage:      jr.usage,
						ViaField:   jr.containerField,
						StepOrder:  snode.Order,
					})
				}
			}
		}
	}
}

func classifyLineageStep(ps *Step) (role, executor string) {
	role = ps.Role
	if ps.IsSource {
		role = "source"
	} else if ps.IsDeliver {
		role = "deliver"
	}
	switch {
	case ps.IsGroupSource, ps.IsGroupDeliver:
		return role, "group"
	case ps.IsSQL:
		return role, "sql"
	case ps.Use == "csv/source", ps.Use == "csv/deliver":
		return role, "csv"
	case ps.Use == "http/enrich", ps.Use == "http/deliver":
		return role, "http"
	case ps.Participant == adapters.KindHuman:
		return role, "human"
	case ps.Participant == adapters.KindAgent:
		return role, "agent"
	case ps.Participant == adapters.KindText:
		return role, "text"
	case ps.Participant == "ai":
		return role, "ai"
	default:
		return role, "vendor"
	}
}

func lineageCostLabel(ps *Step) string {
	switch {
	case ps.CostUnset:
		return "unset"
	case ps.CostEstimate != nil:
		unit := "rec"
		if _, ok := ps.Config["cost_per_request_usd"]; ok {
			unit = "req"
		}
		return fmt.Sprintf("$%g/%s", *ps.CostEstimate, unit)
	case ps.IsSQL, ps.IsGroupSource, ps.IsGroupDeliver, ps.Use == "csv/source", ps.Use == "http/enrich":
		return "$0"
	case ps.RunnerOwned():
		return "--"
	default:
		return "$?"
	}
}

func lineageCacheLabel(ps *Step) string {
	if ps.CacheOff {
		return "0d"
	}
	if ps.Cache > 0 {
		return pipeline.FormatCache(ps.Cache)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Queries: Unused & Trace
// ---------------------------------------------------------------------------

// ComputeUnused finds all written fields and questions with zero later
// declared/inferred (non-guard) readers.
func (g *LineageGraph) ComputeUnused() UnusedReport {
	rep := UnusedReport{
		PipelineFields: []UnusedItem{},
		Questions:      []UnusedItem{},
		VendorFields:   []UnusedItem{},
	}

	writersByNode := map[string][]LineageEdge{}
	readersByNode := map[string][]LineageEdge{}
	for _, e := range g.Edges {
		switch e.Direction {
		case "write", "group_out":
			writersByNode[e.Target] = append(writersByNode[e.Target], e)
		case "read", "group_in", "gate":
			readersByNode[e.Source] = append(readersByNode[e.Source], e)
		}
	}

	sortedNodes := append([]LineageNode(nil), g.Nodes...)
	sort.Slice(sortedNodes, func(i, j int) bool {
		a, b := sortedNodes[i], sortedNodes[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.EntityType != b.EntityType {
			return a.EntityType < b.EntityType
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.AskStep < b.AskStep
	})

	for _, n := range sortedNodes {
		if n.Kind == "group" {
			continue
		}
		ws := writersByNode[n.ID]
		if len(ws) == 0 {
			continue
		}
		hasRealReader := false
		var might []MightReadEntry
		for _, r := range readersByNode[n.ID] {
			if r.Confidence == "might-read" {
				might = append(might, MightReadEntry{
					Step:     r.Target,
					Detail:   r.Detail,
					Narrowed: r.Usage == "narrowed-like",
				})
				continue
			}
			if r.Usage != "guard" {
				hasRealReader = true
			}
		}
		if hasRealReader {
			continue
		}

		wset := map[string]bool{}
		for _, w := range ws {
			wset[w.Source] = true
		}
		if might == nil {
			might = []MightReadEntry{}
		}
		item := UnusedItem{
			ID:          n.ID,
			Name:        n.Name,
			Kind:        n.Kind,
			EntityType:  n.EntityType,
			OriginKind:  n.OriginKind,
			AskStep:     n.AskStep,
			WrittenBy:   sortedKeys(wset),
			MightReadBy: might,
		}
		switch {
		case n.Kind == "question":
			rep.Questions = append(rep.Questions, item)
		case n.OriginKind == "pipeline" || n.OriginKind == "source":
			rep.PipelineFields = append(rep.PipelineFields, item)
		default:
			rep.VendorFields = append(rep.VendorFields, item)
		}
	}
	return rep
}

// ResolveNodes matches a query against node ID, exact name, `<scope>:<name>`,
// or case-insensitive substring.
func (g *LineageGraph) ResolveNodes(query string) []LineageNode {
	q := strings.TrimSpace(query)
	for _, n := range g.Nodes {
		if n.ID == q {
			return []LineageNode{n}
		}
	}
	var exact []LineageNode
	for _, n := range g.Nodes {
		if n.Name == q {
			exact = append(exact, n)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	if left, right, ok := strings.Cut(q, ":"); ok {
		var scoped []LineageNode
		for _, n := range g.Nodes {
			if n.Name == right && (n.AskStep == left || strings.HasSuffix(n.AskStep, "/"+left) || n.EntityType == left) {
				scoped = append(scoped, n)
			}
		}
		if len(scoped) > 0 {
			return scoped
		}
	}
	ql := strings.ToLower(q)
	var sub []LineageNode
	for _, n := range g.Nodes {
		if strings.Contains(strings.ToLower(n.Name), ql) || strings.Contains(strings.ToLower(n.ID), ql) {
			sub = append(sub, n)
		}
	}
	return sub
}

// Trace walks backwards (upstream writers and inputs) and forwards (downstream
// readers and derived outputs) respecting causal step order and overwrites of
// scratchpad fields (`typesafe.state`, `typesafe.answers`).
func (g *LineageGraph) Trace(query string, includeMightRead bool) TraceResult {
	targets := g.ResolveNodes(query)
	res := TraceResult{Query: query, Matches: make([]TraceMatch, 0, len(targets))}

	nodeByID := map[string]LineageNode{}
	for _, n := range g.Nodes {
		nodeByID[n.ID] = n
	}
	stepByID := map[string]LineageStep{}
	for _, s := range g.Steps {
		stepByID[s.ID] = s
	}

	stepInputs := map[string][]LineageEdge{}
	stepOutputs := map[string][]LineageEdge{}
	nodeWriters := map[string][]LineageEdge{}
	nodeReaders := map[string][]LineageEdge{}

	for _, e := range g.Edges {
		switch e.Direction {
		case "write", "group_out":
			stepOutputs[e.Source] = append(stepOutputs[e.Source], e)
			nodeWriters[e.Target] = append(nodeWriters[e.Target], e)
		case "read", "group_in", "gate":
			if !includeMightRead && e.Confidence == "might-read" {
				continue
			}
			stepInputs[e.Target] = append(stepInputs[e.Target], e)
			nodeReaders[e.Source] = append(nodeReaders[e.Source], e)
		}
	}

	overwriteFields := map[string]bool{"typesafe.state": true, "typesafe.answers": true}

	reachingWriters := func(nid string, beforeOrder int) []LineageEdge {
		var ws []LineageEdge
		for _, w := range nodeWriters[nid] {
			if beforeOrder == 0 || w.StepOrder < beforeOrder {
				ws = append(ws, w)
			}
		}
		if len(ws) == 0 {
			return nil
		}
		if n, ok := nodeByID[nid]; ok && overwriteFields[n.Name] && beforeOrder > 0 {
			latest := ws[0]
			for _, w := range ws[1:] {
				if w.StepOrder > latest.StepOrder {
					latest = w
				}
			}
			return []LineageEdge{latest}
		}
		return ws
	}

	for _, node := range targets {
		directWriters := append([]LineageEdge(nil), nodeWriters[node.ID]...)
		directReaders := append([]LineageEdge(nil), nodeReaders[node.ID]...)

		// Upstream causal BFS
		type upItem struct {
			id          string
			depth       int
			beforeOrder int
		}
		type upKey struct {
			id          string
			beforeOrder int
		}
		var upEdges []TracedEdge
		seenUp := map[upKey]bool{{node.ID, 0}: true}
		qUp := []upItem{{id: node.ID, depth: 0, beforeOrder: 0}}
		for len(qUp) > 0 {
			cur := qUp[0]
			qUp = qUp[1:]
			if _, isNode := nodeByID[cur.id]; isNode {
				for _, we := range reachingWriters(cur.id, cur.beforeOrder) {
					upEdges = append(upEdges, TracedEdge{Depth: cur.depth + 1, LineageEdge: we})
					k := upKey{we.Source, we.StepOrder}
					if !seenUp[k] {
						seenUp[k] = true
						qUp = append(qUp, upItem{id: we.Source, depth: cur.depth + 1, beforeOrder: we.StepOrder})
					}
				}
			} else if st, isStep := stepByID[cur.id]; isStep {
				for _, re := range stepInputs[cur.id] {
					if re.Confidence == "might-read" || re.Usage == "anchor" {
						continue
					}
					upEdges = append(upEdges, TracedEdge{Depth: cur.depth + 1, LineageEdge: re})
					k := upKey{re.Source, st.Order}
					if !seenUp[k] {
						seenUp[k] = true
						qUp = append(qUp, upItem{id: re.Source, depth: cur.depth + 1, beforeOrder: st.Order})
					}
				}
			}
		}

		// Downstream causal BFS
		type downItem struct {
			id         string
			depth      int
			afterOrder int
		}
		minW := 0
		for i, w := range directWriters {
			if i == 0 || w.StepOrder < minW {
				minW = w.StepOrder
			}
		}
		var downEdges []TracedEdge
		seenDown := map[string]bool{node.ID: true}
		qDown := []downItem{{id: node.ID, depth: 0, afterOrder: minW}}
		for len(qDown) > 0 {
			cur := qDown[0]
			qDown = qDown[1:]
			if n, isNode := nodeByID[cur.id]; isNode {
				nextOverwrite := 0
				if overwriteFields[n.Name] {
					for _, w := range nodeWriters[cur.id] {
						if w.StepOrder > cur.afterOrder && (nextOverwrite == 0 || w.StepOrder < nextOverwrite) {
							nextOverwrite = w.StepOrder
						}
					}
				}
				for _, re := range nodeReaders[cur.id] {
					if re.StepOrder <= cur.afterOrder {
						continue
					}
					if nextOverwrite > 0 && re.StepOrder > nextOverwrite {
						continue
					}
					downEdges = append(downEdges, TracedEdge{Depth: cur.depth + 1, LineageEdge: re})
					if re.Confidence == "might-read" {
						continue
					}
					if !seenDown[re.Target] {
						seenDown[re.Target] = true
						qDown = append(qDown, downItem{id: re.Target, depth: cur.depth + 1, afterOrder: re.StepOrder})
					}
				}
			} else if st, isStep := stepByID[cur.id]; isStep {
				for _, we := range stepOutputs[cur.id] {
					downEdges = append(downEdges, TracedEdge{Depth: cur.depth + 1, LineageEdge: we})
					if !seenDown[we.Target] {
						seenDown[we.Target] = true
						qDown = append(qDown, downItem{id: we.Target, depth: cur.depth + 1, afterOrder: st.Order})
					}
				}
			}
		}

		res.Matches = append(res.Matches, TraceMatch{
			Node:            node,
			DirectWriters:   directWriters,
			DirectReaders:   directReaders,
			UpstreamEdges:   upEdges,
			DownstreamEdges: downEdges,
		})
	}
	return res
}

// ---------------------------------------------------------------------------
// Text & JSON Formatters
// ---------------------------------------------------------------------------

// WriteUnused writes a plain-text audit of unread pipeline fields, questions,
// and vendor binding surplus fields.
func WriteUnused(w io.Writer, g *LineageGraph) {
	u := g.Unused
	fmt.Fprintln(w, "unused pipeline fields (no declared/inferred later reader):")
	if len(u.PipelineFields) == 0 {
		fmt.Fprintln(w, "  (none)")
	}
	for _, item := range u.PipelineFields {
		line := fmt.Sprintf("  - %s (%s)  <- %s", item.Name, item.EntityType, strings.Join(item.WrittenBy, ", "))
		if len(item.MightReadBy) > 0 {
			parts := make([]string, 0, len(item.MightReadBy))
			for _, m := range item.MightReadBy {
				parts = append(parts, fmt.Sprintf("%s [%s]", m.Step, m.Detail))
			}
			line += "  | might-read: " + strings.Join(parts, ", ")
		}
		fmt.Fprintln(w, line)
	}

	fmt.Fprintln(w, "\nunused typesafe/ask questions:")
	if len(u.Questions) == 0 {
		fmt.Fprintln(w, "  (none — every question is read by a later step)")
	}
	for _, item := range u.Questions {
		fmt.Fprintf(w, "  - %s:%s (%s)\n", item.AskStep, item.Name, item.EntityType)
	}

	fmt.Fprintf(w, "\nunused vendor binding surplus fields (%d):\n", len(u.VendorFields))
	byWriter := map[string][]string{}
	for _, item := range u.VendorFields {
		k := strings.Join(item.WrittenBy, ", ")
		byWriter[k] = append(byWriter[k], item.Name)
	}
	wKeys := make([]string, 0, len(byWriter))
	for k := range byWriter {
		wKeys = append(wKeys, k)
	}
	sort.Strings(wKeys)
	for _, k := range wKeys {
		fmt.Fprintf(w, "  %s: %s\n", k, strings.Join(byWriter[k], ", "))
	}
}

// WriteTrace writes a plain-text causal trace for one field or question query.
func WriteTrace(w io.Writer, g *LineageGraph, query string) {
	tr := g.Trace(query, true)
	if len(tr.Matches) == 0 {
		fmt.Fprintf(w, "no field or question matching %q\n", query)
		return
	}
	nodeByID := map[string]LineageNode{}
	for _, n := range g.Nodes {
		nodeByID[n.ID] = n
	}

	for idx, m := range tr.Matches {
		if idx > 0 {
			fmt.Fprintln(w)
		}
		n := m.Node
		head := fmt.Sprintf("%s [%s, entity=%s, origin=%s]", n.Name, n.Kind, n.EntityType, n.OriginKind)
		if n.AskStep != "" {
			head += fmt.Sprintf(" (from %s)", n.AskStep)
		}
		fmt.Fprintln(w, head)
		if len(n.Aliases) > 0 {
			fmt.Fprintf(w, "  copied via: %s\n", strings.Join(n.Aliases, ", "))
		}
		fmt.Fprintln(w, "  written by:")
		if len(m.DirectWriters) == 0 {
			fmt.Fprintln(w, "    (external / pre-existing ledger field)")
		}
		for _, we := range m.DirectWriters {
			fmt.Fprintf(w, "    <- %s  [%s: %s]\n", we.Source, we.Confidence, we.Detail)
		}
		fmt.Fprintln(w, "  read by:")
		if len(m.DirectReaders) == 0 {
			fmt.Fprintln(w, "    (none — unread downstream)")
		}
		for _, re := range m.DirectReaders {
			extra := ""
			if re.Usage != "" {
				extra = " (" + re.Usage + ")"
			}
			fmt.Fprintf(w, "    -> %s  [%s: %s]%s\n", re.Target, re.Confidence, re.Detail, extra)
		}

		// Compact transitive summary (depth > 1)
		var upLines []string
		seenLine := map[string]bool{}
		for _, ue := range m.UpstreamEdges {
			if ue.Depth <= 1 || ue.Direction != "read" {
				continue
			}
			lbl := ue.Source
			if sn, ok := nodeByID[ue.Source]; ok {
				lbl = sn.Name
			}
			line := fmt.Sprintf("d%d: %s -> %s [%s]", ue.Depth, lbl, ue.Target, ue.Confidence)
			if !seenLine[line] {
				seenLine[line] = true
				upLines = append(upLines, line)
			}
		}
		if len(upLines) > 0 {
			fmt.Fprintln(w, "  upstream inputs (transitive):")
			limit := len(upLines)
			if limit > 25 {
				limit = 25
			}
			for _, l := range upLines[:limit] {
				fmt.Fprintln(w, "    "+l)
			}
			if len(upLines) > limit {
				fmt.Fprintf(w, "    ... +%d more\n", len(upLines)-limit)
			}
		}

		var downLines []string
		seenDown := map[string]bool{}
		for _, de := range m.DownstreamEdges {
			if de.Depth <= 1 {
				continue
			}
			var line string
			if de.Direction == "write" || de.Direction == "group_out" {
				lbl := de.Target
				if dn, ok := nodeByID[de.Target]; ok {
					lbl = dn.Name
				}
				line = fmt.Sprintf("d%d: %s writes %s [%s]", de.Depth, de.Source, lbl, de.Confidence)
			} else {
				lbl := de.Source
				if sn, ok := nodeByID[de.Source]; ok {
					lbl = sn.Name
				}
				extra := ""
				if de.Usage != "" {
					extra = " (" + de.Usage + ")"
				}
				line = fmt.Sprintf("d%d: %s -> %s [%s]%s", de.Depth, lbl, de.Target, de.Confidence, extra)
			}
			if !seenDown[line] {
				seenDown[line] = true
				downLines = append(downLines, line)
			}
		}
		if len(downLines) > 0 {
			fmt.Fprintln(w, "  downstream flow (transitive):")
			limit := len(downLines)
			if limit > 25 {
				limit = 25
			}
			for _, l := range downLines[:limit] {
				fmt.Fprintln(w, "    "+l)
			}
			if len(downLines) > limit {
				fmt.Fprintf(w, "    ... +%d more\n", len(downLines)-limit)
			}
		}
	}
}

// WriteLineageJSON writes the canonical lineage JSON document.
func WriteLineageJSON(w io.Writer, g *LineageGraph) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(g)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

var reYAMLStepID = regexp.MustCompile(`^\s*-\s*id:\s*([A-Za-z0-9_-]+)`)

func extractYAMLStepComments(path string) map[string]string {
	out := map[string]string{}
	if path == "" {
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var buf []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			buf = append(buf, strings.TrimSpace(strings.TrimLeft(trimmed, "#")))
		} else if m := reYAMLStepID.FindStringSubmatch(line); m != nil {
			if len(buf) > 0 {
				text := strings.Join(buf, " ")
				if len(text) > 260 {
					text = text[:260] + "…"
				}
				out[m[1]] = text
			}
			buf = nil
		} else {
			buf = nil
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedMapKeys(m map[string]map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
