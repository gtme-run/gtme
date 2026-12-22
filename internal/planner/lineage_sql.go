package planner

import (
	"regexp"
	"sort"
	"strings"
)

// sqlAnalysis holds the inferred field lineage extracted from a sql/* step's query.
type sqlAnalysis struct {
	exactReads       map[string]bool
	fieldEntityHints map[string]map[string]bool
	likePatterns     []sqlLikePattern
	outputs          map[string]bool
	copies           map[string]map[string]bool // output_field -> source ledger fields
	jsonReads        []sqlJSONRead
	filterFieldUsage map[string]string // field -> "pass" | "reason-only" | "anchor"
	groupsRead       map[string]bool
	relationsUsed    map[string]bool
	crossRecord      bool
}

type sqlLikePattern struct {
	pattern  string
	narrowed bool
}

type sqlJSONRead struct {
	containerField string
	questionKey    string
	usage          string // "", "pass", "guard", "reason-only"
}

type sqlProjection struct {
	expr  string
	alias string
}

type sqlCTE struct {
	name string
	body string
}

var (
	reSQLCrossTable   = regexp.MustCompile(`(?i)\b(relations|group_membership|group_members)\b`)
	reSQLRelationEq   = regexp.MustCompile(`(?i)\brelation\s*=\s*'([^']+)'`)
	reSQLGroupEq      = regexp.MustCompile(`(?i)\bgroup_name\s*=\s*'([^']+)'`)
	reSQLGroupIn      = regexp.MustCompile(`(?i)\bgroup_name\s+IN\s*\(([^)]+)\)`)
	reSQLSingleQuote  = regexp.MustCompile(`'([^']+)'`)
	reSQLWithPrefix   = regexp.MustCompile(`(?is)^WITH\s+(?:RECURSIVE\s+)?`)
	reSQLCTEHead      = regexp.MustCompile(`(?i)^([A-Za-z_][A-Za-z0-9_]*)\s+AS\s*\(`)
	reSQLSelectPrefix = regexp.MustCompile(`(?is)^SELECT\s+(?:DISTINCT\s+)?`)
	reSQLAsAlias      = regexp.MustCompile(`(?is)\s+AS\s+(?:"([^"]+)"|([A-Za-z_][A-Za-z0-9_]*))\s*$`)
	reSQLFieldEq      = regexp.MustCompile(`(?i)(?:\b([A-Za-z_][A-Za-z0-9_]*)\.)?field\s*=\s*'([^']+)'`)
	reSQLFieldIn      = regexp.MustCompile(`(?i)(?:\b([A-Za-z_][A-Za-z0-9_]*)\.)?field\s+IN\s*\(([^)]+)\)`)
	reSQLFieldLike    = regexp.MustCompile(`(?i)(?:\b([A-Za-z_][A-Za-z0-9_]*)\.)?field\s+LIKE\s*'([^']+)'`)
	reSQLAliasValue   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\.value\b`)
	reSQLBareCol      = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*\.)?([A-Za-z_][A-Za-z0-9_]*)$`)
	reSQLDirectCopy   = regexp.MustCompile(`(?i)^\s*(?:json\s*\(\s*)?(?:[A-Za-z_][A-Za-z0-9_]*\.)?value\s*\)?\s*$`)
	reSQLDirectIdent  = regexp.MustCompile(`(?i)^\s*(?:json\s*\(\s*)?[A-Za-z_][A-Za-z0-9_.]+\s*\)?\s*$`)
	reSQLJSONExtract  = regexp.MustCompile(`(?i)json_extract\s*\(\s*([^,]+?)\s*,\s*'\$\.([A-Za-z0-9_]+)(?:\.[^']*)?'\s*\)`)
	reSQLWhere        = regexp.MustCompile(`(?is)\bWHERE\b(.*)$`)
	reSQLWorksAt      = regexp.MustCompile(`(?i)relation\s*=\s*'works_at'`)
)

func stripSQLComments(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	inSQ, inDQ := false, false
	for i := 0; i < n; i++ {
		ch := sql[i]
		if inSQ {
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && sql[i+1] == '\'' {
					b.WriteByte(sql[i+1])
					i++
					continue
				}
				inSQ = false
			}
			continue
		}
		if inDQ {
			b.WriteByte(ch)
			if ch == '"' {
				inDQ = false
			}
			continue
		}
		if ch == '\'' {
			inSQ = true
			b.WriteByte(ch)
		} else if ch == '"' {
			inDQ = true
			b.WriteByte(ch)
		} else if ch == '-' && i+1 < n && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			if i < n {
				b.WriteByte('\n')
			}
		} else if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			i++
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func splitTopLevelCommas(text string) []string {
	var parts []string
	var buf strings.Builder
	depth := 0
	inSQ, inDQ := false, false
	n := len(text)
	for i := 0; i < n; i++ {
		ch := text[i]
		if inSQ {
			buf.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && text[i+1] == '\'' {
					buf.WriteByte(text[i+1])
					i++
					continue
				}
				inSQ = false
			}
			continue
		}
		if inDQ {
			buf.WriteByte(ch)
			if ch == '"' {
				inDQ = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSQ = true
			buf.WriteByte(ch)
		case '"':
			inDQ = true
			buf.WriteByte(ch)
		case '(':
			depth++
			buf.WriteByte(ch)
		case ')':
			if depth > 0 {
				depth--
			}
			buf.WriteByte(ch)
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(buf.String()))
				buf.Reset()
				continue
			}
			buf.WriteByte(ch)
		default:
			buf.WriteByte(ch)
		}
	}
	if tail := strings.TrimSpace(buf.String()); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

func parseCTEsAndMain(sql string) ([]sqlCTE, string) {
	s := strings.TrimSpace(stripSQLComments(sql))
	loc := reSQLWithPrefix.FindStringIndex(s)
	if loc == nil {
		return nil, s
	}
	pos := loc[1]
	n := len(s)
	var ctes []sqlCTE
	for pos < n {
		for pos < n && isSpace(s[pos]) {
			pos++
		}
		m := reSQLCTEHead.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		name := s[pos+m[2] : pos+m[3]]
		pos += m[1]
		depth := 1
		start := pos
		inSQ, inDQ := false, false
		for pos < n && depth > 0 {
			ch := s[pos]
			if inSQ {
				if ch == '\'' {
					if pos+1 < n && s[pos+1] == '\'' {
						pos += 2
						continue
					}
					inSQ = false
				}
			} else if inDQ {
				if ch == '"' {
					inDQ = false
				}
			} else {
				switch ch {
				case '\'':
					inSQ = true
				case '"':
					inDQ = true
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						goto cteDone
					}
				}
			}
			pos++
		}
	cteDone:
		body := strings.TrimSpace(s[start:pos])
		ctes = append(ctes, sqlCTE{name: name, body: body})
		if pos < n && s[pos] == ')' {
			pos++
		}
		for pos < n && isSpace(s[pos]) {
			pos++
		}
		if pos < n && s[pos] == ',' {
			pos++
			continue
		}
		break
	}
	return ctes, strings.TrimSpace(s[pos:])
}

func findTopLevelFrom(rest string) int {
	depth := 0
	inSQ, inDQ := false, false
	n := len(rest)
	for i := 0; i < n; i++ {
		ch := rest[i]
		if inSQ {
			if ch == '\'' {
				if i+1 < n && rest[i+1] == '\'' {
					i++
					continue
				}
				inSQ = false
			}
			continue
		}
		if inDQ {
			if ch == '"' {
				inDQ = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSQ = true
		case '"':
			inDQ = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && i+4 <= n && strings.EqualFold(rest[i:i+4], "FROM") {
				prevOK := i == 0 || !isIdentChar(rest[i-1])
				nextOK := i+4 == n || !isIdentChar(rest[i+4])
				if prevOK && nextOK {
					return i
				}
			}
		}
	}
	return n
}

func extractSelectProjections(selectSQL string) []sqlProjection {
	s := strings.TrimSpace(selectSQL)
	loc := reSQLSelectPrefix.FindStringIndex(s)
	if loc == nil {
		return nil
	}
	rest := s[loc[1]:]
	fromIdx := findTopLevelFrom(rest)
	projText := strings.TrimSpace(rest[:fromIdx])
	var out []sqlProjection
	for _, item := range splitTopLevelCommas(projText) {
		if m := reSQLAsAlias.FindStringSubmatchIndex(item); m != nil {
			alias := ""
			if m[2] >= 0 {
				alias = item[m[2]:m[3]]
			} else if m[4] >= 0 {
				alias = item[m[4]:m[5]]
			}
			expr := strings.TrimSpace(item[:m[0]])
			out = append(out, sqlProjection{expr: expr, alias: alias})
		} else {
			out = append(out, sqlProjection{expr: item})
		}
	}
	return out
}

func extractFromWhere(selectSQL string) string {
	s := strings.TrimSpace(selectSQL)
	loc := reSQLSelectPrefix.FindStringIndex(s)
	if loc == nil {
		return selectSQL
	}
	rest := s[loc[1]:]
	fromIdx := findTopLevelFrom(rest)
	if fromIdx >= len(rest) {
		return ""
	}
	return rest[fromIdx:]
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// containsBareIdent checks whether ident appears in expr not preceded by '.' or ident char
// and not followed by '(' or ident char.
func containsBareIdent(expr, ident string) bool {
	if ident == "" {
		return false
	}
	n := len(expr)
	m := len(ident)
	for i := 0; i+m <= n; i++ {
		if expr[i:i+m] != ident {
			continue
		}
		if i > 0 && (isIdentChar(expr[i-1]) || expr[i-1] == '.') {
			continue
		}
		if i+m < n && isIdentChar(expr[i+m]) {
			continue
		}
		// Skip function calls like ident(...)
		j := i + m
		for j < n && isSpace(expr[j]) {
			j++
		}
		if j < n && expr[j] == '(' {
			continue
		}
		return true
	}
	return false
}

// containsQualifiedIdent checks whether `prefix.col` appears in expr as an identifier.
func containsQualifiedIdent(expr, prefix, col string) bool {
	target := prefix + "." + col
	n := len(expr)
	m := len(target)
	for i := 0; i+m <= n; i++ {
		if expr[i:i+m] != target {
			continue
		}
		if i > 0 && isIdentChar(expr[i-1]) {
			continue
		}
		if i+m < n && isIdentChar(expr[i+m]) {
			continue
		}
		return true
	}
	return false
}

func sqlLikeToRegex(pat string) *regexp.Regexp {
	var b strings.Builder
	b.WriteByte('^')
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '%':
			b.WriteString(".*")
		case '_':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(pat[i : i+1]))
		}
	}
	b.WriteByte('$')
	return regexp.MustCompile(b.String())
}

func analyzeSQL(sql, stepRole, stepEntityType, traverseFrom string) *sqlAnalysis {
	res := &sqlAnalysis{
		exactReads:       map[string]bool{},
		fieldEntityHints: map[string]map[string]bool{},
		outputs:          map[string]bool{},
		copies:           map[string]map[string]bool{},
		filterFieldUsage: map[string]string{},
		groupsRead:       map[string]bool{},
		relationsUsed:    map[string]bool{},
	}

	cleaned := stripSQLComments(sql)
	if reSQLCrossTable.MatchString(cleaned) {
		res.crossRecord = true
	}
	for _, m := range reSQLRelationEq.FindAllStringSubmatch(cleaned, -1) {
		res.relationsUsed[m[1]] = true
	}
	for _, m := range reSQLGroupEq.FindAllStringSubmatch(cleaned, -1) {
		res.groupsRead[m[1]] = true
	}
	for _, m := range reSQLGroupIn.FindAllStringSubmatch(cleaned, -1) {
		for _, g := range reSQLSingleQuote.FindAllStringSubmatch(m[1], -1) {
			res.groupsRead[g[1]] = true
		}
	}

	ctes, mainSQL := parseCTEsAndMain(cleaned)

	type sqlBlock struct {
		name   string
		sql    string
		isMain bool
	}
	blocks := make([]sqlBlock, 0, len(ctes)+1)
	for _, c := range ctes {
		blocks = append(blocks, sqlBlock{name: c.name, sql: c.body})
	}
	blocks = append(blocks, sqlBlock{name: "__main__", sql: mainSQL, isMain: true})

	cteColFields := map[string]map[string]map[string]bool{}

	addEntityHint := func(fname, ent string) {
		if ent == "" {
			return
		}
		if res.fieldEntityHints[fname] == nil {
			res.fieldEntityHints[fname] = map[string]bool{}
		}
		res.fieldEntityHints[fname][ent] = true
	}

	inferAliasEntity := func(block, alias string) string {
		if alias == "" {
			return stepEntityType
		}
		hasWorksAt := res.relationsUsed["works_at"] || reSQLWorksAt.MatchString(block)
		if !hasWorksAt {
			return stepEntityType
		}
		q := regexp.QuoteMeta(alias)
		if regexp.MustCompile(`(?i)\b` + q + `\.identity_id\s*=\s*[A-Za-z_][A-Za-z0-9_]*\.to_id\b`).MatchString(block) {
			return "company"
		}
		if regexp.MustCompile(`(?i)\b` + q + `\.identity_id\s*=\s*[A-Za-z_][A-Za-z0-9_]*\.from_id\b`).MatchString(block) {
			return "person"
		}
		if regexp.MustCompile(`(?i)\b` + q + `\.identity_id\s*=\s*[A-Za-z_][A-Za-z0-9_]*\.company\b`).MatchString(block) {
			return "company"
		}
		if regexp.MustCompile(`(?i)\b` + q + `\.identity_id\s*=\s*[A-Za-z_][A-Za-z0-9_]*\.pid\b`).MatchString(block) {
			return "person"
		}
		if regexp.MustCompile(`(?i)\b` + q + `\.identity_id\s*=\s*rr\.identity_id\b`).MatchString(block) {
			if traverseFrom != "" {
				return traverseFrom
			}
			return stepEntityType
		}
		return stepEntityType
	}

	stopKeywords := map[string]bool{
		"ON": true, "WHERE": true, "LEFT": true, "INNER": true,
		"JOIN": true, "GROUP": true, "ORDER": true, "LIMIT": true, "AS": true,
	}

	for _, blk := range blocks {
		localCTEAliases := map[string]string{}
		for cname := range cteColFields {
			reRef := regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+` + regexp.QuoteMeta(cname) + `(?:\s+(?:AS\s+)?([A-Za-z_][A-Za-z0-9_]*))?`)
			for _, m := range reRef.FindAllStringSubmatch(blk.sql, -1) {
				al := m[1]
				if al != "" && !stopKeywords[strings.ToUpper(al)] {
					localCTEAliases[al] = cname
				} else {
					localCTEAliases[cname] = cname
				}
			}
		}

		aliasToFields := map[string]map[string]bool{}
		aliasHasLike := map[string][]string{}

		addAliasField := func(al, fname string) {
			if aliasToFields[al] == nil {
				aliasToFields[al] = map[string]bool{}
			}
			aliasToFields[al][fname] = true
		}

		for _, m := range reSQLFieldEq.FindAllStringSubmatch(blk.sql, -1) {
			al, fname := m[1], m[2]
			res.exactReads[fname] = true
			addAliasField(al, fname)
			addEntityHint(fname, inferAliasEntity(blk.sql, al))
		}
		for _, m := range reSQLFieldIn.FindAllStringSubmatch(blk.sql, -1) {
			al := m[1]
			for _, f := range reSQLSingleQuote.FindAllStringSubmatch(m[2], -1) {
				fname := f[1]
				res.exactReads[fname] = true
				addAliasField(al, fname)
				addEntityHint(fname, inferAliasEntity(blk.sql, al))
			}
		}
		for _, m := range reSQLFieldLike.FindAllStringSubmatch(blk.sql, -1) {
			al, pat := m[1], m[2]
			aliasHasLike[al] = append(aliasHasLike[al], pat)
		}

		likeAliases := make([]string, 0, len(aliasHasLike))
		for al := range aliasHasLike {
			likeAliases = append(likeAliases, al)
		}
		sort.Strings(likeAliases)
		for _, al := range likeAliases {
			narrowed := len(aliasToFields[al]) > 0
			for _, pat := range aliasHasLike[al] {
				res.likePatterns = append(res.likePatterns, sqlLikePattern{pattern: pat, narrowed: narrowed})
			}
		}

		resolveExprFields := func(expr string) map[string]bool {
			found := map[string]bool{}
			for _, fm := range reSQLFieldEq.FindAllStringSubmatch(expr, -1) {
				found[fm[2]] = true
			}
			for _, vm := range reSQLAliasValue.FindAllStringSubmatch(expr, -1) {
				al := vm[1]
				if fs := aliasToFields[al]; len(fs) > 0 {
					if !(len(aliasHasLike[al]) > 0 && len(found) > 0) {
						for f := range fs {
							found[f] = true
						}
					}
				}
			}
			if len(aliasToFields[""]) > 0 && containsBareIdent(expr, "value") {
				for f := range aliasToFields[""] {
					found[f] = true
				}
			}
			for lalias, cname := range localCTEAliases {
				for col, cfields := range cteColFields[cname] {
					if containsQualifiedIdent(expr, lalias, col) {
						for f := range cfields {
							found[f] = true
						}
					}
				}
			}
			seenCTEs := map[string]bool{}
			for _, cname := range localCTEAliases {
				if seenCTEs[cname] {
					continue
				}
				seenCTEs[cname] = true
				for col, cfields := range cteColFields[cname] {
					if containsBareIdent(expr, col) {
						for f := range cfields {
							found[f] = true
						}
					}
				}
			}
			return found
		}

		projs := extractSelectProjections(blk.sql)
		colMap := map[string]map[string]bool{}
		for _, pr := range projs {
			srcFields := resolveExprFields(pr.expr)
			if !blk.isMain {
				if pr.alias != "" {
					colMap[pr.alias] = srcFields
				} else if bm := reSQLBareCol.FindStringSubmatch(strings.TrimSpace(pr.expr)); bm != nil {
					colMap[bm[1]] = srcFields
				}
			} else {
				if pr.alias != "" && pr.alias != "identity_id" && pr.alias != "parent_id" && pr.alias != "pass" && pr.alias != "reason" {
					res.outputs[pr.alias] = true
					if reSQLDirectCopy.MatchString(pr.expr) || (len(srcFields) == 1 && reSQLDirectIdent.MatchString(pr.expr)) {
						if res.copies[pr.alias] == nil {
							res.copies[pr.alias] = map[string]bool{}
						}
						for sf := range srcFields {
							res.copies[pr.alias][sf] = true
						}
					}
				}
			}
		}
		if !blk.isMain {
			cteColFields[blk.name] = colMap
		}

		scanJSON := func(text, usageTag string) {
			for _, jm := range reSQLJSONExtract.FindAllStringSubmatch(text, -1) {
				arg := strings.TrimSpace(jm[1])
				qkey := jm[2]
				containers := resolveExprFields(arg)
				if len(containers) == 0 {
					containers = map[string]bool{"typesafe.answers": true}
				}
				cnames := make([]string, 0, len(containers))
				for cf := range containers {
					cnames = append(cnames, cf)
				}
				sort.Strings(cnames)
				for _, cf := range cnames {
					res.jsonReads = append(res.jsonReads, sqlJSONRead{
						containerField: cf,
						questionKey:    qkey,
						usage:          usageTag,
					})
				}
			}
		}

		if blk.isMain && stepRole == "filter" {
			var passExprs, reasonExprs, otherExprs []string
			for _, pr := range projs {
				switch pr.alias {
				case "pass":
					passExprs = append(passExprs, pr.expr)
				case "reason":
					reasonExprs = append(reasonExprs, pr.expr)
				default:
					otherExprs = append(otherExprs, pr.expr)
				}
			}
			fw := extractFromWhere(blk.sql)
			passFields := map[string]bool{}
			reasonFields := map[string]bool{}

			for _, e := range passExprs {
				for f := range resolveExprFields(e) {
					passFields[f] = true
				}
				scanJSON(e, "pass")
			}
			for _, e := range reasonExprs {
				for f := range resolveExprFields(e) {
					reasonFields[f] = true
				}
				scanJSON(e, "reason-only")
			}
			for _, e := range otherExprs {
				for f := range resolveExprFields(e) {
					passFields[f] = true
				}
				scanJSON(e, "")
			}
			scanJSON(fw, "pass")
			if wm := reSQLWhere.FindStringSubmatch(fw); wm != nil {
				wNoField := reSQLFieldEq.ReplaceAllString(wm[1], "")
				for f := range resolveExprFields(wNoField) {
					passFields[f] = true
				}
			}
			for f := range res.exactReads {
				switch {
				case passFields[f]:
					res.filterFieldUsage[f] = "pass"
				case reasonFields[f]:
					res.filterFieldUsage[f] = "reason-only"
				default:
					res.filterFieldUsage[f] = "anchor"
				}
			}
		} else {
			if blk.isMain && len(res.copies) > 0 {
				for _, pr := range projs {
					scanJSON(pr.expr, "")
				}
				scanJSON(extractFromWhere(blk.sql), "guard")
			} else {
				scanJSON(blk.sql, "")
			}
		}
	}

	// Deduplicate jsonReads keeping highest priority usage ("pass" > "" > "guard" > "reason-only")
	prio := map[string]int{"pass": 3, "": 2, "guard": 1, "reason-only": 0}
	type jkey struct{ cf, qk string }
	best := map[jkey]string{}
	var order []jkey
	for _, jr := range res.jsonReads {
		k := jkey{jr.containerField, jr.questionKey}
		if cur, ok := best[k]; !ok {
			best[k] = jr.usage
			order = append(order, k)
		} else if prio[jr.usage] > prio[cur] {
			best[k] = jr.usage
		}
	}
	deduped := make([]sqlJSONRead, 0, len(order))
	for _, k := range order {
		deduped = append(deduped, sqlJSONRead{
			containerField: k.cf,
			questionKey:    k.qk,
			usage:          best[k],
		})
	}
	res.jsonReads = deduped
	return res
}
