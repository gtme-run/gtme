package planner

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gtme-run/gtme/internal/adapters"
	"github.com/gtme-run/gtme/internal/registry"
)

// refuseAs says why a step may not carry `as:` (SPEC §9, ADR-070) and what
// to do instead, or "" when its role may. A step that already names its
// output is told which key does it. dynamic marks an adapter whose provides
// come from its config rather than its manifest (http/enrich).
func refuseAs(use, role string, isSource, dynamic bool) string {
	const copyInstead = "drop as:, and copy the field under a new name with a sql/transform step"
	switch {
	case isSource:
		return "as: is only valid on an enrich or verify step, not on the source — " + copyInstead
	case use == SQLTransformID:
		return fmt.Sprintf("as: is not valid on %s, which already names its output — name it in with: {provides: [...]}", use)
	case use == SQLFilterID:
		return fmt.Sprintf("as: is not valid on %s, which writes a verdict and no fields — drop as:", use)
	case use == GroupDeliverID || role == adapters.RoleDeliver:
		return fmt.Sprintf("as: is only valid on an enrich or verify step (%s is a deliver) — drop as:; variables: names what a delivery sends", use)
	case adapters.ParticipantKind(use) != "":
		return fmt.Sprintf("as: is not valid on %s, which already names its output — name it with the step's provides:", use)
	case dynamic:
		return fmt.Sprintf("as: is not valid on %s, which already names its output — name it in with: {field: <name>}", use)
	case use == SQLTraverseID || (role != adapters.RoleEnrich && role != adapters.RoleVerify):
		return fmt.Sprintf("as: is only valid on an enrich or verify step (%s has role %q) — %s", use, role, copyInstead)
	}
	return ""
}

// checkAs validates an `as:` map against the adapter's outputs (SPEC §7):
// every key is a vendor-namespaced field the adapter provides, every value a
// vendor-namespaced name that is no other output of the step. The adapter's
// own names count as outputs even when they are themselves renamed, so a
// map can't swap two names and leave each meaning the other.
func checkAs(stepID, use string, as map[string]string, provides []string) []string {
	var namespaced []string
	provided := map[string]bool{}
	for _, f := range provides {
		provided[f] = true
		if registry.IsNamespaced(f) {
			namespaced = append(namespaced, f)
		}
	}
	if len(namespaced) == 0 {
		return []string{fmt.Sprintf("as: %s provides no vendor-namespaced field, and only those can be renamed — drop as:", use)}
	}

	var msgs []string
	writtenBy := map[string]string{}
	for _, from := range sortedKeys(as) {
		to := as[from]
		switch {
		case !registry.IsNamespaced(from):
			msgs = append(msgs, fmt.Sprintf("as: %q can't be renamed: only a vendor-namespaced field can, and a canonical one keeps its name — leave it out (%s provides %s)",
				from, use, strings.Join(namespaced, ", ")))
			continue
		case !provided[from]:
			msgs = append(msgs, fmt.Sprintf("as: %s does not provide %q — name one of %s", use, from, strings.Join(namespaced, ", ")))
			continue
		}
		if !registry.IsNamespaced(to) {
			leaf := to
			if leaf == "" {
				leaf = from[strings.LastIndex(from, ".")+1:]
			}
			msgs = append(msgs, fmt.Sprintf("as: %s can't be written as %q: the new name must be vendor-namespaced, never canonical — use a dotted name such as %s.%s",
				from, to, stepID, leaf))
			continue
		}
		other, taken := writtenBy[to]
		if !taken && to != from && provided[to] {
			other, taken = to, true
		}
		if taken {
			msgs = append(msgs, fmt.Sprintf("as: %s can't be written as %q, which is another output of this step (%s) — choose another name", from, to, other))
			continue
		}
		writtenBy[to] = from
	}
	return msgs
}

// mappedProvides is the step's effective provides: the adapter's names with
// the mapped ones in place, sorted.
func mappedProvides(provides []string, as map[string]string) []string {
	out := make([]string, 0, len(provides))
	for _, f := range provides {
		if to, ok := as[f]; ok {
			f = to
		}
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// RenameOutput applies `as:` to one validated RECORD (SPEC §7, ADR-070):
// fields and confidences move from the adapter's names to the step's. A step
// without `as:` gets its maps back untouched. An adapter with open-ended
// provides may emit a field the plan could not see; one that lands on a
// mapped name is refused rather than overwritten.
func (s *Step) RenameOutput(fields map[string]any, confidence map[string]float64) (map[string]any, map[string]float64, error) {
	if len(s.As) == 0 {
		return fields, confidence, nil
	}
	out := make(map[string]any, len(fields))
	for f, v := range fields {
		name := s.outputName(f)
		if _, taken := out[name]; taken {
			return nil, nil, fmt.Errorf("as: the adapter also returned a field named %q, the name this step gives another field — choose another name in as:", name)
		}
		out[name] = v
	}
	var conf map[string]float64
	if confidence != nil {
		conf = make(map[string]float64, len(confidence))
		for f, c := range confidence {
			conf[s.outputName(f)] = c
		}
	}
	return out, conf, nil
}

func (s *Step) outputName(field string) string {
	if to, ok := s.As[field]; ok {
		return to
	}
	return field
}

// providesLabels lists the step's provides for `gtme plan`, each renamed
// field with the adapter's name beside it (SPEC §7).
func (s *Step) providesLabels() []string {
	if len(s.As) == 0 {
		return s.Provides
	}
	adapterName := make(map[string]string, len(s.As))
	for from, to := range s.As {
		adapterName[to] = from
	}
	out := make([]string, 0, len(s.Provides))
	for _, f := range s.Provides {
		if from, ok := adapterName[f]; ok {
			f = fmt.Sprintf("%s (adapter's %s)", f, from)
		}
		out = append(out, f)
	}
	return out
}

// renamedHint explains a missing need that an earlier step's adapter does
// provide, under the name that step writes instead.
func renamedHint(missing []string, steps []Step) string {
	var parts []string
	for _, field := range missing {
		for i := range steps {
			if to, ok := steps[i].As[field]; ok {
				parts = append(parts, fmt.Sprintf("step %q writes %s as %s (as:)", steps[i].ID, field, to))
			}
		}
	}
	return strings.Join(parts, "; ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
