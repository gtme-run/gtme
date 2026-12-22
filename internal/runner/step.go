package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gtme-run/gtme/internal/adapters"
	"github.com/gtme-run/gtme/internal/binding"
	"github.com/gtme-run/gtme/internal/httpx"
	"github.com/gtme-run/gtme/internal/identity"
	"github.com/gtme-run/gtme/internal/ledger"
	"github.com/gtme-run/gtme/internal/pipeline"
	"github.com/gtme-run/gtme/internal/planner"
	"github.com/gtme-run/gtme/internal/protocol"
)

// item is one record's trip through one step.
type item struct {
	identityID string
	key        protocol.Key
	fields     map[string]any
	// fetched names the projected fields whose provenance is an external
	// fetch (SPEC §10.3, ADR-035) — what an AI step fences.
	fetched  []string
	idem     string // deliver steps
	varsHash string // hash of resolved variables (ADR-045), deliver steps

	advanced bool // state moved to this step
	verdict  bool // a VERDICT arrived (filter steps)
	output   bool // a RECORD arrived
	failed   bool // this step failed the record; nothing advances it now
	attested bool // an ATTEST arrived (attesting deliver steps)
	// dispatched marks a record handed to a session; a step that stops
	// (ADR-065) counts the rest not sent. errored marks a record an ERROR
	// named: nothing the session says about it later answers it (SPEC §5).
	dispatched bool
	errored    bool
	// token is the in-flight handle this record is being collected under
	// (ADR-038); pending marks a PENDING that covered it this session.
	token   string
	pending bool
	// signature and input are the judgment cache keys (ADR-039) for a
	// participant step's record, recorded on its done event.
	signature string
	input     string
	// referent is the field_values.id of the of: value (ADR-048) — what a
	// review's or edit's outputs record as what they were about.
	referent string
	// children counts the records a traverse step minted or coalesced from
	// this parent (ADR-054): what its done event and the receipt's out/empty
	// read.
	children int
}

// bump mutates a step's stats under the lock.
func (r *runner) bump(st *planner.Step, f func(*StepStat)) {
	stat := r.stat(st)
	r.mu.Lock()
	defer r.mu.Unlock()
	f(stat)
}

// runStep executes one non-source step.
func (r *runner) runStep(ctx context.Context, i int) error {
	st := &r.plan.Steps[i]
	r.stat(st) // ensure the step appears in the receipt even with zero records
	prev := r.plan.PrevState(i)

	records, err := r.l.RunRecords(ctx, r.runID)
	if err != nil {
		return err
	}

	gate, err := r.membershipGate(ctx, st)
	if err != nil {
		return err
	}

	stub := r.stubbed(st)
	if heldOnCrash(st) && !r.dry {
		if err := r.holdOpenDispatches(ctx, st); err != nil {
			return err
		}
	}
	// Deliver preflight (SPEC §8, ADR-040): before any record moves, ask a
	// preflighting adapter whether the live target is fit to send to. A
	// dry run reports; an armed run stops the step on blocked. A simulated
	// run performs zero network calls, so the target is not read: the
	// preflight is a counted gap on the receipt, and --dry-run is where the
	// target gets checked.
	if st.IsDeliver && st.Manifest != nil && st.Manifest.Preflights && !stub {
		if r.simulate {
			r.bump(st, func(s *StepStat) {
				s.Preflight = "simulated"
				s.PreflightReason = "the target is not read under --simulate; --dry-run checks it"
			})
		} else if err := r.preflight(ctx, st); err != nil {
			return err
		}
	}
	// Records left in flight by an earlier session of this run (ADR-038)
	// are collected under their token rather than dispatched again.
	tokens, err := r.l.PendingTokens(ctx, r.runID, st.ID)
	if err != nil {
		return err
	}
	// After a traverse only its children move forward (SPEC §7, ADR-054):
	// its parents share their state but finished there.
	segment, err := r.segmentMembers(ctx, i-1)
	if err != nil {
		return err
	}
	var work []*item
	var sqlWork []string
	for _, rr := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A record that failed a filter stops advancing (SPEC §7). A deliver
		// step's fail verdict is a withheld send, not a stop (SPEC §8, ADR-031).
		if r.stopped(rr) {
			continue
		}
		// Strict ordering: a record is eligible for this step only if the previous
		// step completed it. This is also what makes --resume skip done work.
		if rr.State != prev {
			continue
		}
		if segment != nil && !segment[rr.IdentityID] {
			continue
		}
		// in counts every record eligible at this step (SPEC §8, ADR-053), so
		// the line reconciles: in = out + empty + cached + filtered + failed +
		// gated + skipped + already delivered (+ simulated, held, in flight).
		r.bump(st, func(s *StepStat) { s.In++ })
		if st.WhenStep != "" && !rr.Passed(st.WhenStep) {
			if err := r.gated(ctx, st, rr.IdentityID, "when"); err != nil {
				return err
			}
			continue
		}
		// Membership gates (SPEC §7, ADR-021): require = member of every group,
		// exclude = member of none. Exclusion is the judgment-memory mechanism —
		// a gated record is not dispatched, so nothing re-judges it.
		if gate != nil && !gate(rr.IdentityID) {
			if err := r.gated(ctx, st, rr.IdentityID, "membership"); err != nil {
				return err
			}
			continue
		}

		if stub {
			// A stubbed step under --simulate passes records through untouched: no
			// adapter call, no fields, no verdicts — a counted gap (SPEC §8). A
			// stubbed filter judges nothing, so downstream when: gates will hold
			// records back; that consequence is the gap made visible, not a bug.
			if err := r.l.LogStepEvent(ctx, r.prov(st.ID), rr.IdentityID, "simulated",
				map[string]any{"simulation_gap": true, "outcome": OutcomeSimulated}); err != nil {
				return err
			}
			if err := r.l.SetRunRecordState(ctx, r.runID, rr.IdentityID, st.ID); err != nil {
				return err
			}
			r.bump(st, func(s *StepStat) { s.SimGap = true; s.SimGapRecords++ })
			continue
		}

		if st.IsSQL {
			sqlWork = append(sqlWork, rr.IdentityID)
			continue
		}

		it, err := r.prepare(ctx, st, rr.IdentityID, tokens[rr.IdentityID])
		if err != nil {
			return err
		}
		if it != nil {
			it.token = tokens[rr.IdentityID]
			work = append(work, it)
		}
	}

	if stub {
		r.printStepLine(st)
		return nil
	}
	if st.IsSQL && st.IsTraverse {
		if err := r.runSQLTraverse(ctx, st, sqlWork); err != nil {
			return err
		}
		r.printStepLine(st)
		return nil
	}
	if st.IsSQL {
		if err := r.runSQLStep(ctx, st, sqlWork); err != nil {
			return err
		}
		r.printStepLine(st)
		return nil
	}
	if st.IsText() {
		// A text/* step (SPEC §10 item 10, ADR-057): no session — the
		// runner renders the template per record itself.
		return r.runTextStep(ctx, st, work)
	}
	if st.RunnerOwned() {
		// A human/agent step (SPEC §8, ADR-049): no session — the run asks at
		// a terminal, collects what `gtme answer` recorded, or leaves the
		// records pending in the ledger.
		return r.runParticipantStep(ctx, st, work)
	}
	if st.IsGroupDeliver {
		// The handoff (SPEC §8, ADR-032): no adapter, no network — every
		// record prepare() let through is delivered to the group here. Dry
		// runs never reach this point with work (prepare receipts them).
		for _, it := range work {
			if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "claimed", nil); err != nil {
				return err
			}
			if err := r.advance(ctx, st, it, map[string]any{"group": st.TargetGroup}, nil); err != nil {
				return err
			}
		}
		r.printStepLine(st)
		return nil
	}
	return r.dispatch(ctx, st, work)
}

// preflight runs the preflight session (SPEC §5): OPEN with preflight:
// true, END, and reads the adapter's PREFLIGHT. blocked fails the step
// before a single record is dispatched, unless the run is dry — a
// rehearsal reports and moves on; inconclusive warns; an adapter that
// answers nothing is inconclusive.
func (r *runner) preflight(ctx context.Context, st *planner.Step) error {
	if skip, ok := st.Config["preflight"].(bool); ok && !skip {
		return nil
	}
	sess, err := r.openSession(ctx, st)
	if err != nil {
		return err
	}
	open := r.openMessage(st, nil)
	open.Preflight = true
	sendErr := sess.SendStream([]protocol.Message{open, protocol.End()})

	status, reason := protocol.PreflightInconclusive, "the adapter reported no preflight"
	var checks []protocol.Check
	var destination string
	for {
		m, err := sess.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if werr := sess.Wait(); werr != nil {
				err = werr
			}
			r.logStepFailure(ctx, st, err)
			return fmt.Errorf("runner: %s: preflight: %w", st.ID, err)
		}
		switch m.Type {
		case protocol.TypePreflight:
			status, reason, checks, destination = m.Status, m.Reason, m.Checks, m.Destination
		case protocol.TypeLog:
			r.forwardLog(st, m)
		case protocol.TypeRecord, protocol.TypeVerdict, protocol.TypeAttest:
			return fmt.Errorf("runner: %s: preflight: the adapter sent a %s in a preflight session — it must send nothing", st.ID, m.Type)
		}
	}
	if err := sess.Wait(); err != nil {
		r.logStepFailure(ctx, st, err)
		return fmt.Errorf("runner: %s: preflight: %w", st.ID, err)
	}
	if err := <-sendErr; err != nil && !isBrokenPipe(err) {
		return fmt.Errorf("runner: %s: preflight: %w", st.ID, err)
	}
	switch status {
	case protocol.PreflightOK, protocol.PreflightBlocked, protocol.PreflightInconclusive:
	default:
		reason = fmt.Sprintf("unrecognised preflight status %q", status)
		status = protocol.PreflightInconclusive
	}
	r.bump(st, func(s *StepStat) {
		s.Preflight, s.PreflightReason, s.PreflightChecks = status, reason, checks
		s.PreflightDestination = destination
	})
	detail := map[string]any{"status": status, "reason": reason, "checks": checks}
	if destination != "" {
		detail["destination"] = destination
	}
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), "", "preflight", detail); err != nil {
		return err
	}
	// The destination names what a step configured by id delivers to
	// (SPEC §8, ADR-062).
	dest := ""
	if destination != "" {
		dest = destination + " — "
	}
	switch status {
	case protocol.PreflightInconclusive:
		fmt.Fprintf(r.stderr, "%s [warn]: preflight inconclusive — %s%s; proceeding\n", st.ID, dest, reason)
	case protocol.PreflightBlocked:
		fmt.Fprintf(r.stderr, "%s: preflight BLOCKED — %s%s\n", st.ID, dest, reason)
		if r.dry {
			return nil
		}
		return fmt.Errorf("runner: %s: preflight blocked — %s (nothing was sent; fix the target and run again, or --resume)", st.ID, reason)
	default:
		fmt.Fprintf(r.stderr, "%s: preflight ok — %s%d check(s)\n", st.ID, dest, len(checks))
	}
	return nil
}

// membershipGate loads the step's require/exclude membership sets once and
// returns a per-record predicate, or nil when the step declares no gates.
func (r *runner) membershipGate(ctx context.Context, st *planner.Step) (func(string) bool, error) {
	if len(st.Require) == 0 && len(st.Exclude) == 0 {
		return nil, nil
	}
	load := func(names []string) ([]map[string]bool, error) {
		sets := make([]map[string]bool, 0, len(names))
		for _, name := range names {
			g, err := r.l.GetGroup(ctx, name)
			if err != nil {
				return nil, fmt.Errorf("runner: %s: %w", st.ID, err)
			}
			set, err := r.l.GroupMembership(ctx, g.ID)
			if err != nil {
				return nil, err
			}
			sets = append(sets, set)
		}
		return sets, nil
	}
	required, err := load(st.Require)
	if err != nil {
		return nil, err
	}
	excluded, err := load(st.Exclude)
	if err != nil {
		return nil, err
	}
	return func(identityID string) bool {
		for _, set := range required {
			if !set[identityID] {
				return false
			}
		}
		for _, set := range excluded {
			if set[identityID] {
				return false
			}
		}
		return true
	}, nil
}

// prepare turns one run record into a unit of work for a step, or handles it
// without the adapter — a record whose needs are unsatisfiable fails here, and
// one the ledger (or an earlier delivery) already answers is skipped. A nil item
// with a nil error means "already dealt with".
func (r *runner) prepare(ctx context.Context, st *planner.Step, identityID, token string) (*item, error) {
	projection := ledger.Projection{Fields: st.Needs}
	if st.NeedsAll {
		projection.Fields = nil // everything the ledger knows
	}
	rec, err := r.l.Project(ctx, identityID, projection)
	if err != nil {
		return nil, err
	}
	fields := rec.Fields()
	if err := r.validateNeeds(st, fields); err != nil {
		r.failStat(st, err.Error())
		if err := r.l.LogStepEvent(ctx, r.prov(st.ID), identityID, "failed",
			map[string]any{"reason": err.Error(), "outcome": OutcomeFailed}); err != nil {
			return nil, err
		}
		return nil, nil
	}

	it := &item{
		identityID: identityID,
		key:        protocol.Key{EntityType: rec.Identity.EntityType, IdentityKey: rec.Identity.IdentityKey},
		fields:     fields,
	}
	if isParticipant(st) {
		for name, v := range rec.Values {
			if r.fetchedSource(v.Source) {
				it.fetched = append(it.fetched, name)
			}
		}
		tainted, err := r.textFetched(ctx, identityID, it.fetched, rec)
		if err != nil {
			return nil, err
		}
		it.fetched = tainted
		// The referent (ADR-048): a review or edit of a value the record
		// does not have is a failed record, not a judgment about nothing.
		if st.Of != "" {
			v, ok := rec.Values[st.Of]
			if !ok {
				return nil, r.failItem(ctx, st, it, fmt.Sprintf("of: %s has no value for this record", st.Of))
			}
			it.referent = v.ID
		}
	}

	// A declared field absent at run time (SPEC §7, ADR-053): uses: was
	// validated for availability at plan time, which does not make it present
	// on every record. skip advances the record untouched; fail fails it
	// naming the fields; run (the default) dispatches and the receipt counts.
	var absent []string
	if isParticipant(st) && len(st.Uses) > 0 {
		for _, f := range st.Uses {
			if stringify(fields[f]) == "" {
				absent = append(absent, f)
			}
		}
	}
	if len(absent) > 0 {
		reason := "missing " + strings.Join(absent, ", ")
		switch st.OnMissing {
		case "fail":
			return nil, r.failItem(ctx, st, it, reason)
		case "skip":
			if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done",
				map[string]any{"fields": 0, "skipped": true, "reason": reason, "outcome": OutcomeSkipped}); err != nil {
				return nil, err
			}
			if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
				return nil, err
			}
			r.bump(st, func(s *StepStat) {
				s.Skipped++
				s.MissingSkips = append(s.MissingSkips, RecordVariables{IdentityKey: it.key.IdentityKey, Missing: absent})
			})
			return nil, nil
		}
	}

	skipped, err := r.cacheSkip(ctx, st, it)
	if err != nil {
		return nil, err
	}
	if skipped {
		return nil, nil
	}
	// The judgment cache (SPEC §7, ADR-039): same question, same facts,
	// same answer — unless the step said respend. A record being collected
	// (ADR-038) is past this point by definition.
	if isParticipant(st) {
		it.signature = r.judgmentSignature(st)
		it.input = inputHash(st, r.plan.Pipeline.Name, fields)
		if token == "" && !st.Respend {
			reused, err := r.judgmentSkip(ctx, st, it)
			if err != nil {
				return nil, err
			}
			if reused {
				return nil, nil
			}
		}
	}

	if st.IsDeliver {
		idem, err := r.idempotencyKey(ctx, st, it)
		if err != nil {
			return nil, err
		}
		it.idem = idem
		// Variables resolve before the dedupe decision (ADR-045): under
		// redeliver: on_change, "the same delivery" means the same values.
		rv := resolveVariables(st.Variables, it)
		it.varsHash = hashVariables(rv.Resolved)
		delivered, prior, err := r.l.DeliveredState(ctx, st.Target(), deliveryScope(st), idem)
		if err != nil {
			return nil, err
		}
		if delivered && prior.Status == ledger.DeliveryUnconfirmed {
			// Only --resend-unconfirmed on the run that held it sends it;
			// every other run skips it, whatever redeliver: says.
			if !r.resend || prior.RunID != r.runID || (r.resendKeys != nil && !r.resendKeys[it.key.IdentityKey]) {
				r.bump(st, func(s *StepStat) {
					s.Unconfirmed = append(s.Unconfirmed, HeldRecord{IdentityKey: it.key.IdentityKey, RunID: prior.RunID})
				})
				return nil, nil
			}
		} else if delivered {
			switch st.RedeliverMode {
			case "always":
				// A natively idempotent target re-delivers on request.
			case "on_change":
				if it.varsHash == prior.VariablesHash {
					if err := r.skip(ctx, st, it, "unchanged"); err != nil {
						return nil, err
					}
					return nil, nil
				}
			default:
				if err := r.skip(ctx, st, it, "already_delivered"); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}

		// Suppression (SPEC §8, ADR-021): a chosen contact policy layered above
		// the idempotency floor — skip records touched in the group within the
		// window, receipted with reasons. Applies dry and armed alike (a
		// rehearsal that ignored the policy would rehearse the wrong send).
		held, err := r.suppress(ctx, st, it)
		if err != nil {
			return nil, err
		}
		if held {
			return nil, nil
		}

		// Deliver completeness (SPEC §8, ADR-019): every variables: target must
		// resolve to a non-empty value before the record may send — blank merge
		// fields never do. The policy applies armed and dry alike.
		if len(rv.Missing) > 0 {
			return nil, r.holdMissing(ctx, st, it, rv)
		}
		// A dry run resolves and receipts, but never calls the adapter and
		// never writes a delivery (SPEC §8).
		if r.dry {
			return nil, r.dryDeliver(ctx, st, it, rv)
		}
	}
	if len(absent) > 0 {
		// Dispatched with a declared field absent (on_missing: run): visible
		// on the receipt whatever the operator chose (SPEC §7, ADR-053).
		r.bump(st, func(s *StepStat) {
			s.Missing++
			if s.MissingFields == nil {
				s.MissingFields = map[string]int{}
			}
			for _, f := range absent {
				s.MissingFields[f]++
			}
		})
	}
	return it, nil
}

// hashVariables is the ADR-045 change signature: sha256 over the resolved
// variables, sorted by target, each written as target NUL value NUL.
func hashVariables(resolved map[string]string) string {
	keys := make([]string, 0, len(resolved))
	for k := range resolved {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(resolved[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// resolveVariables renders a record's deliver variables: each target merge
// field with its resolved value, and the ledger fields that had none.
func resolveVariables(vars map[string]string, it *item) RecordVariables {
	rv := RecordVariables{IdentityKey: it.key.IdentityKey, Resolved: map[string]string{}}
	missing := map[string]bool{}
	for target, field := range vars {
		s := stringify(it.fields[field])
		if s == "" {
			missing[field] = true
			continue
		}
		rv.Resolved[target] = s
	}
	for f := range missing {
		rv.Missing = append(rv.Missing, f)
	}
	sort.Strings(rv.Missing)
	return rv
}

// suppress checks the deliver step's suppression window (SPEC §8, ADR-021).
func (r *runner) suppress(ctx context.Context, st *planner.Step, it *item) (bool, error) {
	if st.SuppressGroup == "" {
		return false, nil
	}
	g, err := r.l.GetGroup(ctx, st.SuppressGroup)
	if err != nil {
		return false, fmt.Errorf("runner: %s: %w", st.ID, err)
	}
	last, ok, err := r.l.LastTouched(ctx, g.ID, it.identityID)
	if err != nil {
		return false, err
	}
	age := r.now().Sub(last)
	if !ok || age > st.SuppressWithin {
		return false, nil
	}
	reason := fmt.Sprintf("suppressed: touched in %q %s ago (window %s)",
		g.Name, age.Round(time.Second), pipeline.FormatCache(st.SuppressWithin))
	if err := r.l.SetVerdict(ctx, r.runID, it.identityID, st.ID, false); err != nil {
		return false, err
	}
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done",
		map[string]any{"pass": false, "reason": reason, "outcome": OutcomeSkipped}); err != nil {
		return false, err
	}
	// Suppression gates this step's send, not the record (SPEC §8, ADR-031):
	// it advances, so later steps — and the terminus — still see it.
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return false, err
	}
	r.bump(st, func(s *StepStat) {
		s.Skipped++
		s.Suppressed = append(s.Suppressed, SuppressedRecord{
			IdentityKey: it.key.IdentityKey, Group: g.Name, Age: age.Round(time.Second).String(),
		})
	})
	return true, nil
}

// holdMissing applies on_missing to a record whose variables did not resolve
// (SPEC §8): fail marks it failed (state freezes, it does not advance); skip
// (the default) records a fail verdict with the missing fields as the reason,
// lists it in the receipt, and advances the record — the withheld send is this
// step's alone, and later steps still see the record (ADR-031).
func (r *runner) holdMissing(ctx context.Context, st *planner.Step, it *item, rv RecordVariables) error {
	reason := "missing " + strings.Join(rv.Missing, ", ")
	if st.OnMissing == "fail" {
		return r.failItem(ctx, st, it, reason)
	}
	if err := r.l.SetVerdict(ctx, r.runID, it.identityID, st.ID, false); err != nil {
		return err
	}
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done",
		map[string]any{"pass": false, "reason": reason, "outcome": OutcomeSkipped}); err != nil {
		return err
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return err
	}
	r.bump(st, func(s *StepStat) {
		s.Skipped++
		s.MissingSkips = append(s.MissingSkips, rv)
	})
	return nil
}

// dryDeliver records what WOULD have been sent — the resolved variables land in
// step_events (event='dry_run') and the receipt; deliveries stays untouched, so
// the armed run behaves as if the dry run never happened (SPEC §8).
func (r *runner) dryDeliver(ctx context.Context, st *planner.Step, it *item, rv RecordVariables) error {
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "dry_run",
		map[string]any{"variables": rv.Resolved, "outcome": OutcomeHeldDry}); err != nil {
		return err
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return err
	}
	r.bump(st, func(s *StepStat) {
		s.DryRun = append(s.DryRun, rv)
		if st.IsGroupDeliver {
			s.TargetGroup = st.TargetGroup
			s.GroupWould++
		}
	})
	return nil
}

// validateNeeds checks a projection against the step's needs: the manifest's
// schema for an adapter step; a runner-owned deliver (group/deliver) has no
// static floor — variables: completeness is checked by prepare.
func (r *runner) validateNeeds(st *planner.Step, fields map[string]any) error {
	if st.Manifest == nil {
		return nil
	}
	return st.Manifest.ValidateNeeds(fields)
}

// stringify renders a projected value for a merge field; empty means missing.
func stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(raw)
	}
}

// dispatch runs a step's eligible records through adapter sessions with a worker
// pool, and reports the step's tally. Shared by `gtme run` and pipe mode.
func (r *runner) dispatch(ctx context.Context, st *planner.Step, work []*item) error {
	if len(work) == 0 {
		r.printStepLine(st)
		return nil
	}

	// Collections first — one session per token, its OPEN carrying the token
	// — then fresh work in the usual chunks (ADR-038).
	var chunks [][]*item
	byToken := map[string][]*item{}
	var fresh []*item
	var tokenOrder []string
	for _, it := range work {
		if it.token == "" {
			fresh = append(fresh, it)
			continue
		}
		if _, seen := byToken[it.token]; !seen {
			tokenOrder = append(tokenOrder, it.token)
		}
		byToken[it.token] = append(byToken[it.token], it)
	}
	for _, t := range tokenOrder {
		chunks = append(chunks, byToken[t])
	}
	if len(fresh) > 0 {
		chunks = append(chunks, chunk(fresh, chunkSize(st, len(fresh), r.conc))...)
	}
	workers := r.conc
	if workers > len(chunks) {
		workers = len(chunks)
	}

	queue := make(chan []*item)
	var wg sync.WaitGroup
	var once, halt, stopOnce sync.Once
	var fatal error
	var stopped *stepStop
	// stop closes on a runner-side failure (#82): the ledger or the runner,
	// not the adapter, failed, so every further chunk would be dispatched —
	// and for a paid step billed — with nothing recordable. It closes too
	// when the step stops (SPEC §8 "A step that stops", ADR-065): a fail_run
	// or an auth failure says every later session fails the same way.
	// Chunks already in a session finish; the rest stay at the previous state
	// for a resume.
	stop := make(chan struct{})
	halted := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A crashed chunk fails the step but not the pool: the worker
			// keeps draining, or with every worker gone the unbuffered send
			// below would block forever (#77). A chunk taken after the stop
			// never opens a session.
			for c := range queue {
				if halted() {
					continue
				}
				if err := r.processChunk(ctx, st, c); err != nil {
					var ss *stepStop
					if errors.As(err, &ss) {
						stopOnce.Do(func() { stopped = ss })
						halt.Do(func() { close(stop) })
						continue
					}
					once.Do(func() { fatal = err })
					var crash *sessionCrash
					if !errors.As(err, &crash) {
						halt.Do(func() { close(stop) })
					}
				}
			}
		}()
	}
	finish := func() error {
		if stopped != nil {
			return r.stepStopped(ctx, st, work, stopped)
		}
		r.printStepLine(st)
		return fatal
	}
	for _, c := range chunks {
		if halted() {
			break
		}
		select {
		case queue <- c:
		case <-stop:
		case <-ctx.Done():
			close(queue)
			wg.Wait()
			// The records already dispatched are settled above — answered,
			// failed, or held (ADR-060); the rest never left.
			if stopped != nil || fatal != nil {
				return finish()
			}
			r.printStepLine(st)
			return fmt.Errorf("runner: %s: interrupted", st.ID)
		}
	}
	close(queue)
	wg.Wait()
	return finish()
}

// stepStopped settles a step that stopped (SPEC §8 "A step that stops",
// ADR-065): the records never dispatched get no event and stay where they
// were, counted not sent; the step-level failed event carries
// detail.stopped, so `gtme runs RUN_ID` rebuilds the line.
func (r *runner) stepStopped(ctx context.Context, st *planner.Step, work []*item, stop *stepStop) error {
	notSent := 0
	for _, it := range work {
		if !it.dispatched {
			notSent++
		}
	}
	r.bump(st, func(s *StepStat) {
		s.NotSent = notSent
		s.StopReason = stop.reason
	})
	_ = r.l.LogStepEvent(context.WithoutCancel(ctx), r.prov(st.ID), "", "failed", map[string]any{
		"error": stop.Error(),
		"stopped": map[string]any{
			"verdict":  protocol.VerdictFailRun,
			"reason":   stop.reason,
			"not_sent": notSent,
		},
	})
	r.printStepLine(st)
	return stop
}

// printStepLine reports a step's tally on stderr as it finishes.
func (r *runner) printStepLine(st *planner.Step) {
	stat := r.stat(st)
	r.mu.Lock()
	defer r.mu.Unlock()
	line := fmt.Sprintf("%s: %d in, %d out", st.ID, stat.In, stat.Out)
	if stat.Empty > 0 {
		// Beside out (SPEC §8, ADR-053): out + empty is what advanced.
		line += fmt.Sprintf(", %d empty", stat.Empty)
	}
	line += fmt.Sprintf(", %d cached, %d filtered, %d failed", stat.CacheSkips, stat.Filtered, stat.Failed)
	if stat.AlreadyDelivered > 0 {
		line += fmt.Sprintf(", %d already delivered", stat.AlreadyDelivered)
	}
	if stat.Gated > 0 {
		line += fmt.Sprintf(", %d gated", stat.Gated)
	}
	if stat.Skipped > 0 {
		line += fmt.Sprintf(", %d skipped", stat.Skipped)
	}
	if stat.SimGapRecords > 0 {
		line += fmt.Sprintf(", %d simulated", stat.SimGapRecords)
	}
	if n := len(stat.DryRun); n > 0 {
		line += fmt.Sprintf(", %d held (dry run)", n)
	}
	if n := len(stat.Unconfirmed); n > 0 {
		line += fmt.Sprintf(", %d unconfirmed", n)
	}
	switch {
	case stat.InFlight > 0 && stat.Awaiting != "":
		line += fmt.Sprintf(", %d awaiting %s", stat.InFlight, stat.Awaiting)
	case stat.InFlight > 0:
		line += fmt.Sprintf(", %d in flight", stat.InFlight)
	}
	if stat.Missing > 0 {
		line += " (" + missingNote(stat) + ")"
	}
	if stat.StopReason != "" {
		// A step that stopped (SPEC §8, ADR-065): the rest were never sent.
		line += fmt.Sprintf(", %d not sent — stopped: %s", stat.NotSent, stat.StopReason)
	}
	if st.IsTraverse {
		// Two populations (SPEC §8, ADR-054): in counts parents and
		// reconciles as for any step; traversed and coalesced count children.
		line += fmt.Sprintf(" — %d traversed (%s), %d already in this run", stat.Traversed, stat.ChildType, stat.Coalesced)
	}
	fmt.Fprintln(r.stderr, line)
}

// missingNote renders "8 missing web.homepage" — records dispatched with a
// declared uses: field absent, and which fields (SPEC §7, ADR-053).
func missingNote(stat *StepStat) string {
	fields := make([]string, 0, len(stat.MissingFields))
	for f := range stat.MissingFields {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	return fmt.Sprintf("%d missing %s", stat.Missing, strings.Join(fields, ", "))
}

// cacheSkip skips a record whose output this step already knows, within the
// step's freshness window (SPEC §7). Only enrich and verify steps are cacheable:
// filters and composes are cheap-to-rerun judgements, deliveries have their own
// idempotency, and a source has no input to key on.
func (r *runner) cacheSkip(ctx context.Context, st *planner.Step, it *item) (bool, error) {
	if st.Cache <= 0 || len(st.Provides) == 0 {
		return false, nil
	}
	if st.Role != adapters.RoleEnrich && st.Role != adapters.RoleVerify {
		return false, nil
	}
	cached, err := r.l.Project(ctx, it.identityID, ledger.Projection{
		Fields:           st.Provides,
		DefaultFreshness: st.Cache,
	})
	if err != nil {
		return false, err
	}
	reason := "fresh_in_ledger"
	if !cached.Has(st.Provides...) {
		// A provides schema may declare optional fields the adapter did not return,
		// so "all fields present" is too strict on its own. Falling back to
		// provenance answers the question the cache actually exists to answer: have
		// we already paid this adapter for this record, recently? Only an answer
		// given under the same as: is this step's (ADR-070).
		last, ok, err := r.l.LastAnswerBySource(ctx, it.identityID, st.Manifest.Source(), st.As)
		if err != nil {
			return false, err
		}
		if !ok || r.now().Sub(last) > st.Cache {
			return false, nil
		}
		reason = "already_answered_by_adapter"
	}
	if err := r.skip(ctx, st, it, reason); err != nil {
		return false, err
	}
	return true, nil
}

// judgmentSkip reuses a stored judgment when one matches the record's cache
// keys within the step's window (ADR-039): a filter re-applies its verdict
// (pass advances, fail freezes), a compose has nothing to write. Receipted
// as skipped_cache with reason same_judgment.
func (r *runner) judgmentSkip(ctx context.Context, st *planner.Step, it *item) (bool, error) {
	var since time.Time
	if st.Cache > 0 {
		since = r.now().Add(-st.Cache)
	}
	j, found, err := r.l.LastJudgment(ctx, it.identityID, it.signature, it.input, since)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	// A reused judgment's cost was never estimated (ADR-039): avoided_usd
	// is null, which the receipt prints as ?. A reused fail is also
	// filtered, and says so (ADR-064).
	detail := map[string]any{"reason": "same_judgment", "signature": it.signature, "input": it.input, "judged_in": j.RunID,
		"outcome": OutcomeCached, "avoided_usd": nil}
	if st.Role == adapters.RoleFilter && !(j.Pass != nil && *j.Pass) {
		detail["pass"] = false
	}
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "skipped_cache", detail); err != nil {
		return false, err
	}
	if st.Role == adapters.RoleFilter {
		pass := j.Pass != nil && *j.Pass
		if err := r.l.SetVerdict(ctx, r.runID, it.identityID, st.ID, pass); err != nil {
			return false, err
		}
		if !pass {
			r.bump(st, func(s *StepStat) { s.CacheSkips++; s.Filtered++; s.AvoidedUnknown = true })
			return true, nil
		}
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return false, err
	}
	it.advanced = true
	r.emit(it.key, nil)
	r.bump(st, func(s *StepStat) { s.CacheSkips++; s.AvoidedUnknown = true })
	return true, nil
}

// skip advances a record past a step without calling the adapter.
func (r *runner) skip(ctx context.Context, st *planner.Step, it *item, reason string) error {
	detail := map[string]any{"reason": reason, "outcome": OutcomeCached, "avoided_usd": nil}
	if ledger.AlreadyDeliveredReason(reason) {
		detail = map[string]any{"reason": reason, "outcome": OutcomeAlreadyDelivered}
	} else if st.CostEstimate != nil {
		detail["avoided_usd"] = *st.CostEstimate
	}
	if err := r.advancePast(ctx, st, it, detail); err != nil {
		return err
	}
	if ledger.AlreadyDeliveredReason(reason) {
		// The destination already has it (SPEC §8, ADR-062): not re-sending is
		// the contract, not a saving, so it is neither cached nor avoided.
		r.bump(st, func(s *StepStat) { s.AlreadyDelivered++ })
		return nil
	}
	r.bump(st, func(s *StepStat) {
		s.CacheSkips++
		if st.CostEstimate != nil {
			s.AvoidedUSD += *st.CostEstimate
		} else {
			s.AvoidedUnknown = true
		}
	})
	return nil
}

// advancePast records a skipped_cache event with its detail (the reason and
// its outcome) and moves the record past the step.
func (r *runner) advancePast(ctx context.Context, st *planner.Step, it *item, detail map[string]any) error {
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "skipped_cache", detail); err != nil {
		return err
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return err
	}
	it.advanced = true
	r.emit(it.key, nil)
	return nil
}

// deliveryScope is the resolved value of the config key the manifest names
// in idempotency_scope (SPEC §6, §8; ADR-044): the campaign for instantly,
// the object for attio, the path for csv/deliver. Empty — an undeclared
// scope, a group handoff, or an unset key — means unscoped (”).
func deliveryScope(st *planner.Step) string {
	if st.Manifest == nil || st.Manifest.IdempotencyScope == "" {
		return ""
	}
	v, ok := st.Config[st.Manifest.IdempotencyScope]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// idempotencyKey is the value of the configured field, defaulting to the
// identity key (SPEC §8).
func (r *runner) idempotencyKey(ctx context.Context, st *planner.Step, it *item) (string, error) {
	field := st.Idempotency
	if field == "" {
		return it.key.IdentityKey, nil
	}
	if v, ok := it.fields[field]; ok {
		return canonicalIdempotency(v), nil
	}
	rec, err := r.l.Project(ctx, it.identityID, ledger.Projection{Fields: []string{field}})
	if err != nil {
		return "", err
	}
	if v, ok := rec.Values[field]; ok {
		return canonicalIdempotency(v.Any()), nil
	}
	// No value for the idempotency field: fall back to the identity key rather
	// than delivering the same record twice.
	return it.key.IdentityKey, nil
}

// canonicalIdempotency normalizes a delivery key. Whitespace never distinguishes
// two records, and an email is case-insensitive everywhere it matters — so
// "Jane.Doe@Acme.com" and "jane.doe@acme.com" must not both be delivered. Other
// values keep their case, because an external id legitimately can be
// case-sensitive.
func canonicalIdempotency(v any) string {
	s, ok := v.(string)
	if !ok {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	if email := identity.NormalizeEmail(s); email != "" {
		return email
	}
	return strings.TrimSpace(s)
}

// processChunk runs one adapter session over a slice of records.
func (r *runner) processChunk(ctx context.Context, st *planner.Step, items []*item) error {
	byKey := make(map[string]*item, len(items))
	for _, it := range items {
		byKey[it.key.String()] = it
		it.dispatched = true
	}

	msgs := make([]protocol.Message, 0, len(items)+2)
	msgs = append(msgs, r.openMessage(st, items))
	for _, it := range items {
		if err := r.l.LogClaim(ctx, r.prov(st.ID), it.identityID, st.As); err != nil {
			return err
		}
		// A deliver's send may leave the moment the session opens, so the
		// ledger says so first (SPEC §8, ADR-060).
		if st.IsDeliver {
			if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, ledger.EventDispatched, map[string]any{
				"target": st.Target(), "scope": deliveryScope(st), "idempotency": it.idem, "variables_hash": it.varsHash,
			}); err != nil {
				return err
			}
		}
		msgs = append(msgs, protocol.Record(it.key, r.recordFields(st, it), nil))
	}
	msgs = append(msgs, protocol.End())

	sess, err := r.openSession(ctx, st)
	if err != nil {
		return err
	}
	sendErr := sess.SendStream(msgs)
	// What the session says from here on is work already done, often paid
	// for: it is recorded even when an interrupt kills the adapter mid-stream
	// (#135). The signal ends the stream; it does not cancel the bookkeeping.
	signal := ctx
	ctx = context.WithoutCancel(ctx)
	// A deliver session the interrupt killed may have sent: its records are
	// held, not failed (ADR-060), so no run sends them again by habit.
	// stopReason is set by an ERROR fail_run (SPEC §8 "A step that stops",
	// ADR-065): the session ends, and the step with it.
	var stopReason string
	crashed := func(cause error) error {
		if heldOnCrash(st) && signal.Err() != nil {
			return r.holdInterrupted(ctx, st, items, cause)
		}
		if stopReason != "" {
			return r.chunkStopped(ctx, st, items, stopReason, cause)
		}
		// An auth failure stops the step as fail_run does: every later
		// session would present the same credential (SPEC §5, §8).
		if httpx.ExitCodeFor(cause) == exitAuth {
			return r.chunkStopped(ctx, st, items, cause.Error(), cause)
		}
		return r.chunkFailed(ctx, st, items, cause)
	}

	for {
		m, err := sess.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A malformed line is fatal for the session; wait for the process so its
			// own error (usually more informative) wins.
			if werr := sess.Wait(); werr != nil {
				err = werr
			}
			return crashed(err)
		}

		switch m.Type {
		case protocol.TypeRecord:
			if st.IsTraverse {
				// One parent per session: the child RECORD belongs to it,
				// unless an ERROR already settled the parent (SPEC §5).
				if items[0].errored {
					continue
				}
				if err := r.applyTraverseRecord(ctx, st, items[0], m); err != nil {
					return err
				}
				continue
			}
			if err := r.applyRecord(ctx, st, byKey, m); err != nil {
				return err
			}
		case protocol.TypeVerdict:
			if err := r.applyVerdict(ctx, st, byKey, m); err != nil {
				return err
			}
		case protocol.TypeAttest:
			if err := r.applyAttest(ctx, st, byKey, m); err != nil {
				return err
			}
		case protocol.TypePending:
			if err := r.applyPending(ctx, st, items, m); err != nil {
				return err
			}
		case protocol.TypeError:
			if err := r.applyError(ctx, st, byKey, m, &stopReason); err != nil {
				return err
			}
		case protocol.TypeCost:
			id := ""
			if m.Key != nil {
				if it, ok := byKey[m.Key.String()]; ok {
					id = it.identityID
				}
			}
			if err := r.recordCost(ctx, st, id, m); err != nil {
				return err
			}
		case protocol.TypeLog:
			r.forwardLog(st, m)
		case protocol.TypeSchema, protocol.TypeState, protocol.TypeEnd:
			// Informational here; the contract was fixed at plan time.
		}
	}

	if err := sess.Wait(); err != nil {
		return crashed(err)
	}
	// A write error only matters once the adapter has had its say: a filter that
	// stops reading early is not a failure.
	if err := <-sendErr; err != nil && !isBrokenPipe(err) {
		return crashed(err)
	}
	// A fail_run from an adapter that then exited 0: the step stops all the
	// same, and the run's exit code is 1 (SPEC §8).
	if stopReason != "" {
		return r.chunkStopped(ctx, st, items, stopReason, nil)
	}

	// A collected record is settled either way (ADR-038): note which token
	// answered it, so it is not collected twice.
	for _, it := range items {
		if it.token != "" && (it.advanced || it.failed) {
			if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, ledger.EventCollected,
				map[string]any{"token": it.token}); err != nil {
				return err
			}
		}
	}

	// Records the adapter said nothing about: a filter that returns no verdict has
	// failed to judge, anything else simply found nothing and moves on. A record
	// a PENDING covered is neither — it is in flight.
	for _, it := range items {
		if it.advanced || it.pending {
			continue
		}
		if st.IsTraverse {
			// The parent is finished at the traverse (SPEC §7, ADR-054),
			// whether it yielded children or none; its done event counts
			// them, which is what once: and the receipt read.
			if err := r.advance(ctx, st, it, map[string]any{"children": it.children}, nil); err != nil {
				return err
			}
			continue
		}
		if st.Role == adapters.RoleFilter {
			// A verdict already decided this record: a pass advanced it above, a fail
			// freezes it here. No verdict at all means the filter failed to judge.
			if !it.verdict {
				if err := r.failItem(ctx, st, it, "no verdict returned"); err != nil {
					return err
				}
			}
			continue
		}
		if !it.output {
			// Nothing was said, so nothing was judged: the empty advance carries
			// no judgment signature (SPEC §7), or a record an AI step dropped —
			// a reply cut off at max_tokens, an unparseable batch item — would
			// be skipped as same_judgment on every later run, even after the
			// operator fixed the cause.
			it.signature = ""
			if err := r.advance(ctx, st, it, map[string]any{"fields": 0}, nil); err != nil {
				return err
			}
			continue
		}
		// An attesting deliver adapter that acknowledged a record but said
		// nothing about what the target stored: inconclusive (SPEC §5).
		if attesting(st) && !it.attested && !it.failed {
			if err := r.attestInconclusive(ctx, st, it, "the adapter reported no attestation for this record"); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyPending marks every record the session did not answer as in flight
// under the token (SPEC §5, ADR-038): a pending step event each, state
// untouched, nothing downstream sees them, and the run will finish pending.
func (r *runner) applyPending(ctx context.Context, st *planner.Step, items []*item, m protocol.Message) error {
	if strings.TrimSpace(m.Token) == "" {
		fmt.Fprintf(r.stderr, "%s: ignoring a PENDING with no token\n", st.ID)
		return nil
	}
	n := 0
	for _, it := range items {
		if it.advanced || it.failed || it.verdict || it.output || it.pending {
			continue
		}
		it.pending = true
		detail := map[string]any{"token": m.Token}
		for k, v := range m.Detail {
			detail[k] = v
		}
		if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, ledger.EventPending, detail); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return nil
	}
	r.bump(st, func(s *StepStat) {
		s.InFlight += n
		if !containsString(s.Tokens, m.Token) {
			s.Tokens = append(s.Tokens, m.Token)
		}
	})
	return nil
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// attesting reports a deliver step whose adapter declares attests (SPEC §6).
func attesting(st *planner.Step) bool {
	return st.IsDeliver && st.Manifest != nil && st.Manifest.Attests
}

// applyAttest applies a deliver adapter's three-way verdict (SPEC §5/§8,
// ADR-036). confirmed: the delivery advances and its row is refined;
// contradicted: the row is kept with that status (the record exists at the
// target — re-sending would duplicate it) and the record fails;
// inconclusive: advances, accepted, with a receipt warning. Only an adapter
// declaring attests is heard.
func (r *runner) applyAttest(ctx context.Context, st *planner.Step, byKey map[string]*item, m protocol.Message) error {
	if m.Key == nil {
		fmt.Fprintf(r.stderr, "%s: ignoring an ATTEST with no key\n", st.ID)
		return nil
	}
	if !attesting(st) {
		fmt.Fprintf(r.stderr, "%s: ignoring an ATTEST from %s, which does not declare attests\n", st.ID, st.Use)
		return nil
	}
	it, ok := byKey[m.Key.String()]
	if !ok {
		fmt.Fprintf(r.stderr, "%s: ignoring an ATTEST for an unknown key %s\n", st.ID, m.Key)
		return nil
	}
	if it.attested || it.failed || it.advanced || it.errored {
		return nil
	}
	it.attested = true
	switch m.Status {
	case protocol.AttestConfirmed:
		if err := r.advance(ctx, st, it, map[string]any{"attested": m.Status, "reason": m.Reason}, nil); err != nil {
			return err
		}
		if err := r.l.SetDeliveryStatus(ctx, st.Target(), deliveryScope(st), it.idem, ledger.DeliveryConfirmed); err != nil {
			return err
		}
		r.bump(st, func(s *StepStat) { s.Attests = true; s.Confirmed++ })
		return nil
	case protocol.AttestContradicted:
		reason := "contradicted by the target's re-read"
		if m.Reason != "" {
			reason += ": " + m.Reason
		}
		// The record exists at the target: keep the row so idempotency holds,
		// marked for what it is, and fail the record.
		if err := r.l.RecordDelivery(ctx, it.identityID, st.Target(), deliveryScope(st), it.idem, it.varsHash, r.runID); err != nil {
			return err
		}
		if err := r.l.SetDeliveryStatus(ctx, st.Target(), deliveryScope(st), it.idem, ledger.DeliveryContradicted); err != nil {
			return err
		}
		r.bump(st, func(s *StepStat) { s.Attests = true; s.Contradicted++ })
		return r.failItem(ctx, st, it, reason)
	default:
		reason := m.Reason
		if m.Status != protocol.AttestInconclusive {
			reason = fmt.Sprintf("unrecognised attestation status %q", m.Status)
		}
		return r.attestInconclusive(ctx, st, it, reason)
	}
}

// attestInconclusive advances a delivery that could not be confirmed: it
// stays accepted, and the receipt warns (SPEC §8) — failing it would be the
// more dangerous direction to be wrong in (ADR-036).
func (r *runner) attestInconclusive(ctx context.Context, st *planner.Step, it *item, reason string) error {
	it.attested = true
	if err := r.advance(ctx, st, it, map[string]any{"attested": protocol.AttestInconclusive, "reason": reason}, nil); err != nil {
		return err
	}
	fmt.Fprintf(r.stderr, "%s [warn]: %s delivered (accepted) but not confirmed — %s\n", st.ID, it.key.IdentityKey, reason)
	r.bump(st, func(s *StepStat) {
		s.Attests = true
		s.Inconclusive = append(s.Inconclusive, Attestation{IdentityKey: it.key.IdentityKey, Reason: reason})
	})
	return nil
}

func (r *runner) applyRecord(ctx context.Context, st *planner.Step, byKey map[string]*item, m protocol.Message) error {
	if m.Key == nil {
		fmt.Fprintf(r.stderr, "%s: ignoring a RECORD with no key\n", st.ID)
		return nil
	}
	it, ok := byKey[m.Key.String()]
	if !ok {
		fmt.Fprintf(r.stderr, "%s: ignoring a RECORD for an unknown key %s\n", st.ID, m.Key)
		return nil
	}
	if it.errored {
		// An ERROR already settled it (SPEC §5, ADR-065): a later RECORD
		// does not answer it, and a deliver's is never a send.
		return nil
	}
	it.output = true

	// A RECORD with no fields says "nothing acquired for this record" — the
	// same thing as no RECORD at all, except it may carry the payload the
	// adapter threw away (SPEC §10, ADR-053 (4)). There is nothing to
	// validate; the record advances counted empty, and a filter's verdict,
	// if any, still decides it.
	if len(m.Fields) == 0 && st.Role != adapters.RoleFilter && !attesting(st) {
		if err := r.keepPayload(ctx, st, it.identityID, m); err != nil {
			return err
		}
		return r.advance(ctx, st, it, map[string]any{"fields": 0}, nil)
	}

	// Output is validated against the step's provides before it reaches the
	// ledger (SPEC §5) — the declared schema for an AI step that carries one
	// (ADR-033), else the manifest's: an invalid record fails, the run
	// continues. Canonical fields are additionally held to the registry's
	// type, domain and normalized form (SPEC §4a, enforcement layer 2).
	if err := st.ValidateProvides(m.Fields); err != nil {
		return r.failItem(ctx, st, it, err.Error())
	}
	// as: (SPEC §7, ADR-070): checked under the adapter's names, stored under
	// the step's. Everything below — the ledger write, identity keys,
	// references, what passes downstream — sees only the new names.
	var err error
	if m.Fields, m.Confidence, err = st.RenameOutput(m.Fields, m.Confidence); err != nil {
		return r.failItem(ctx, st, it, err.Error())
	}
	if err := r.checkRegistry(it.key.EntityType, m.Fields); err != nil {
		return r.failItem(ctx, st, it, err.Error())
	}

	n, err := r.l.WriteFieldMap(ctx, it.identityID, r.source(st), r.prov(st.ID), m.Fields, m.Confidence)
	if err != nil {
		return err
	}
	if err := r.keepPayload(ctx, st, it.identityID, m); err != nil {
		return err
	}
	// A stronger key may have arrived with the enrichment.
	if len(m.Fields) > 0 {
		if _, err := r.l.UpsertIdentity(ctx, it.key.EntityType, m.Fields, r.prov(st.ID)); err != nil {
			// Not every enrichment carries identifying fields; that is fine.
			_ = err
		}
		// A reference field just written names another identity (SPEC §4a,
		// ADR-054): the relation is written wherever the field is.
		if err := r.writeReferences(ctx, st, it.key.EntityType, it.identityID, m.Fields); err != nil {
			return err
		}
	}
	// A filter's RECORD carries its declared provides (SPEC §5, ADR-033) —
	// stored like any output, pass or fail — but only its VERDICT advances.
	if st.Role == adapters.RoleFilter {
		r.emit(it.key, m.Fields)
		return nil
	}
	// An attesting deliver adapter's acknowledgement waits for its ATTEST
	// (SPEC §5, ADR-036); a silent adapter is settled inconclusive at the
	// end of the session.
	if attesting(st) {
		return nil
	}
	return r.advance(ctx, st, it, map[string]any{"fields": n}, m.Fields)
}

func (r *runner) applyVerdict(ctx context.Context, st *planner.Step, byKey map[string]*item, m protocol.Message) error {
	if m.Key == nil {
		fmt.Fprintf(r.stderr, "%s: ignoring a VERDICT with no key\n", st.ID)
		return nil
	}
	it, ok := byKey[m.Key.String()]
	if !ok {
		fmt.Fprintf(r.stderr, "%s: ignoring a VERDICT for an unknown key %s\n", st.ID, m.Key)
		return nil
	}
	if it.errored {
		return nil // settled by an ERROR (SPEC §5, ADR-065)
	}
	it.verdict = true
	if it.failed {
		// Its RECORD already failed validation at this step: the failure
		// stands, whatever the verdict says (SPEC §5).
		return nil
	}
	pass := m.Passed()
	if err := r.l.SetVerdict(ctx, r.runID, it.identityID, st.ID, pass); err != nil {
		return err
	}
	if !pass {
		r.bump(st, func(s *StepStat) { s.Filtered++ })
		return r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done",
			it.judgmentDetail(map[string]any{"pass": false, "reason": m.Reason, "outcome": OutcomeFiltered}))
	}
	return r.advance(ctx, st, it, map[string]any{"pass": true, "reason": m.Reason}, nil)
}

// advance marks a record done for this step, moves its state forward, and passes
// it downstream in pipe mode.
func (r *runner) advance(ctx context.Context, st *planner.Step, it *item, detail, fields map[string]any) error {
	if it.advanced || it.failed {
		return nil
	}
	// out means the step contributed something (SPEC §8, ADR-053): a
	// field-writing step that advanced a record without writing a field
	// counts it empty. A filter's output is a verdict and a deliver's a
	// send, so their advances are always out. The event says which
	// (ADR-064), so `gtme runs` counts it the same way.
	result := OutcomeOut
	switch {
	case st.IsTraverse && it.children == 0:
		// A parent that yielded nothing counts empty (SPEC §8, ADR-054).
		result = OutcomeEmpty
	case st.IsTraverse:
	case writesFields(st) && fieldsWritten(detail) == 0:
		result = OutcomeEmpty
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["outcome"] = result
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done", it.judgmentDetail(detail)); err != nil {
		return err
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return err
	}
	if st.IsDeliver {
		if err := r.l.RecordDelivery(ctx, it.identityID, st.Target(), deliveryScope(st), it.idem, it.varsHash, r.runID); err != nil {
			return err
		}
		// The handoff itself (SPEC §8, ADR-032): membership in the target
		// group, created on demand. An existing member is not re-asserted.
		if st.IsGroupDeliver {
			g, err := r.l.EnsureGroup(ctx, st.TargetGroup, st.EntityType)
			if err != nil {
				return err
			}
			members, err := r.l.GroupMembership(ctx, g.ID)
			if err != nil {
				return err
			}
			if !members[it.identityID] {
				if err := r.l.AddGroupEvent(ctx, g.ID, it.identityID, ledger.GroupAdded,
					map[string]any{"pipeline": r.plan.Pipeline.Name, "step": st.ID, "handoff": true}, r.runID); err != nil {
					return err
				}
			}
			r.bump(st, func(s *StepStat) { s.TargetGroup = st.TargetGroup; s.GroupAdded++ })
		}
		// Touch scoping (SPEC §8, ADR-021): a successful delivery appends a
		// `touched` event to the step's record: group (pipeline name by
		// default), created on demand. Only armed runs reach this path — dry
		// and simulated deliveries never invoke the adapter.
		if st.RecordGroup != "" {
			g, err := r.l.EnsureGroup(ctx, st.RecordGroup, st.EntityType)
			if err != nil {
				return err
			}
			if err := r.l.AddGroupEvent(ctx, g.ID, it.identityID, ledger.GroupTouched,
				map[string]any{"target": st.Target(), "step": st.ID}, r.runID); err != nil {
				return err
			}
		}
	}
	it.advanced = true
	if result == OutcomeEmpty {
		r.bump(st, func(s *StepStat) { s.Empty++ })
	} else {
		r.bump(st, func(s *StepStat) { s.Out++ })
	}
	if !st.IsTraverse {
		r.emit(it.key, fields)
	}
	return nil
}

// writesFields reports a step whose output is fields — enrich, verify,
// compose, review, sql/transform — as opposed to a verdict or a send.
func writesFields(st *planner.Step) bool {
	if st.IsDeliver || st.IsSource {
		return false
	}
	switch st.Role {
	case adapters.RoleEnrich, adapters.RoleVerify, adapters.RoleCompose, adapters.RoleReview:
		return true
	}
	return false
}

// fieldsWritten reads the "fields" count an advance carries in its detail.
func fieldsWritten(detail map[string]any) int {
	switch n := detail["fields"].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

func (r *runner) failItem(ctx context.Context, st *planner.Step, it *item, reason string) error {
	if it.advanced || it.failed {
		return nil
	}
	it.failed = true
	r.failStat(st, reason)
	// A failure is often the interrupt itself (#135): the receipt counts
	// this record failed, so the ledger records it on a context the signal
	// did not cancel.
	return r.l.LogStepEvent(context.WithoutCancel(ctx), r.prov(st.ID), it.identityID, "failed",
		map[string]any{"reason": reason, "outcome": OutcomeFailed})
}

// failStat counts a failed record and its reason for the receipt.
func (r *runner) failStat(st *planner.Step, reason string) {
	r.bump(st, func(s *StepStat) {
		s.Failed++
		if s.FailReasons == nil {
			s.FailReasons = map[string]int{}
		}
		s.FailReasons[reason]++
	})
}

// heldOnCrash reports a deliver step whose unanswered sends are held after
// a crash (SPEC §8, ADR-060): any adapter-backed deliver, unless the target
// declares idempotency: native — it upserts, so those are simply sent again.
func heldOnCrash(st *planner.Step) bool {
	return st.IsDeliver && !st.IsGroupDeliver &&
		!(st.Manifest != nil && st.Manifest.Idempotency == "native")
}

// holdOpenDispatches holds every send to this step's target that a dead run
// — this one before a crash, or any other whose process is gone — left
// dispatched and unanswered (SPEC §8, ADR-060). Each gets an unconfirmed
// row under the run that sent it, so the check in prepare skips it here and
// in every later run, resumed or not. A living run's sends are in flight,
// not crashed, and are left alone.
func (r *runner) holdOpenDispatches(ctx context.Context, st *planner.Step) error {
	open, err := r.l.OpenDispatches(ctx, st.Target(), deliveryScope(st))
	if err != nil {
		return err
	}
	alive := map[string]bool{}
	for _, d := range open {
		if d.RunID != r.runID {
			live, seen := alive[d.RunID]
			if !seen {
				if live, err = r.l.RunAlive(d.RunID); err != nil {
					return err
				}
				alive[d.RunID] = live
			}
			if live {
				continue
			}
		}
		if err := r.l.HoldDelivery(ctx, d.IdentityID, st.Target(), deliveryScope(st), d.Idempotency, d.VariablesHash, d.RunID); err != nil {
			return err
		}
	}
	return nil
}

// holdInterrupted holds every unanswered record of a deliver session the
// interrupt killed (ADR-060): each may have reached the target, so each gets
// an unconfirmed row instead of a failed event, and the run stops.
func (r *runner) holdInterrupted(ctx context.Context, st *planner.Step, items []*item, cause error) error {
	for _, it := range items {
		if it.advanced || it.failed {
			continue
		}
		if err := r.l.HoldDelivery(ctx, it.identityID, st.Target(), deliveryScope(st), it.idem, it.varsHash, r.runID); err != nil {
			return err
		}
		r.bump(st, func(s *StepStat) {
			s.Unconfirmed = append(s.Unconfirmed, HeldRecord{IdentityKey: it.key.IdentityKey, RunID: r.runID})
		})
	}
	r.logStepFailure(ctx, st, cause)
	return fmt.Errorf("runner: %s: interrupted: %w", st.ID, cause)
}

// recordFields is what a record's RECORD carries. http/deliver also gets the
// delivery's Idempotency-Key (SPEC §10a, ADR-060), under a reserved name the
// binding engine takes out before anything else sees the record.
func (r *runner) recordFields(st *planner.Step, it *item) map[string]any {
	if !st.IsDeliver || st.Manifest == nil || st.Manifest.ID != binding.HTTPDeliverID {
		return it.fields
	}
	out := make(map[string]any, len(it.fields)+1)
	for k, v := range it.fields {
		out[k] = v
	}
	out[binding.IdempotencyKeyField] = DeliveryKey(st.Target(), deliveryScope(st), it.idem)
	return out
}

// DeliveryKey is a delivery's Idempotency-Key (SPEC §10a, ADR-060): the hex
// SHA-256 of target, scope and idempotency key joined by NUL — the same on
// every run and resume.
func DeliveryKey(target, scope, idem string) string {
	sum := sha256.Sum256([]byte(target + "\x00" + scope + "\x00" + idem))
	return hex.EncodeToString(sum[:])
}

// exitAuth is §8's exit code for an auth failure: a session ending with it
// stops the step (SPEC §5, §8 "A step that stops").
const exitAuth = 3

// applyError acts on an ERROR (SPEC §5, §8 "A step that stops", ADR-065).
// fail_record and retry fail the keyed record, skip counts it skipped, and
// fail_run fails it (when keyed) and sets *stop, which ends the session and
// the step. A record an ERROR names is settled: nothing later answers it.
func (r *runner) applyError(ctx context.Context, st *planner.Step, byKey map[string]*item, m protocol.Message, stop *string) error {
	reason := strings.TrimSpace(m.Reason)
	if reason == "" {
		reason = st.Use + " reported " + m.Verdict
	}
	var it *item
	if m.Key != nil {
		it = byKey[m.Key.String()]
		if it == nil {
			fmt.Fprintf(r.stderr, "%s: an ERROR named an unknown key %s\n", st.ID, m.Key)
		}
	}
	switch m.Verdict {
	case protocol.VerdictFailRun:
		if *stop == "" {
			*stop = reason
		}
		if it == nil {
			return nil
		}
		it.errored = true
		return r.failItem(ctx, st, it, reason)
	case protocol.VerdictFailRecord, protocol.VerdictRetry:
		if it == nil {
			return nil
		}
		it.errored = true
		if m.Verdict == protocol.VerdictRetry {
			reason = "gave up retrying: " + reason
		}
		return r.failItem(ctx, st, it, reason)
	case protocol.VerdictSkip:
		if it == nil {
			return nil
		}
		it.errored = true
		return r.errorSkip(ctx, st, it, reason)
	}
	fmt.Fprintf(r.stderr, "%s: ignoring an ERROR with verdict %q\n", st.ID, m.Verdict)
	return nil
}

// errorSkip counts a record skipped for an ERROR's reason and moves it past
// the step without output, as on_missing: skip does (SPEC §8): a deliver's
// send is withheld and writes no deliveries row.
func (r *runner) errorSkip(ctx context.Context, st *planner.Step, it *item, reason string) error {
	if it.advanced || it.failed {
		return nil
	}
	detail := map[string]any{"reason": reason, "skipped": true, "outcome": OutcomeSkipped}
	if st.IsDeliver {
		// A withheld send, not a stop (ADR-031): later steps still see it.
		if err := r.l.SetVerdict(ctx, r.runID, it.identityID, st.ID, false); err != nil {
			return err
		}
		detail["pass"] = false
	}
	if err := r.l.LogStepEvent(ctx, r.prov(st.ID), it.identityID, "done", detail); err != nil {
		return err
	}
	if err := r.l.SetRunRecordState(ctx, r.runID, it.identityID, st.ID); err != nil {
		return err
	}
	it.advanced = true
	r.bump(st, func(s *StepStat) {
		s.Skipped++
		if s.SkipReasons == nil {
			s.SkipReasons = map[string]int{}
		}
		s.SkipReasons[reason]++
	})
	return nil
}

// stepStop is a step that stopped (SPEC §8 "A step that stops"): its reason,
// and the error whose class is the run's exit code (nil: exit 1).
type stepStop struct {
	step   string
	reason string
	cause  error
}

func (e *stepStop) Error() string {
	return fmt.Sprintf("runner: %s: stopped: %s", e.step, e.reason)
}
func (e *stepStop) Unwrap() error { return e.cause }

// chunkStopped fails every record of a stopping session that nothing
// answered, with the stop's reason, and reports the stop. The step-level
// event is dispatch's to write, once it knows how many were never sent.
func (r *runner) chunkStopped(ctx context.Context, st *planner.Step, items []*item, reason string, cause error) error {
	for _, it := range items {
		if it.advanced || it.pending {
			continue
		}
		it.errored = true
		if err := r.failItem(ctx, st, it, reason); err != nil {
			return err
		}
	}
	return &stepStop{step: st.ID, reason: reason, cause: cause}
}

// chunkFailed marks every record in a crashed session as failed and returns the
// fatal error. Output written before the crash stays in the ledger.
func (r *runner) chunkFailed(ctx context.Context, st *planner.Step, items []*item, cause error) error {
	for _, it := range items {
		if it.advanced {
			continue
		}
		if err := r.failItem(ctx, st, it, cause.Error()); err != nil {
			return err
		}
	}
	r.logStepFailure(ctx, st, cause)
	return &sessionCrash{fmt.Errorf("runner: %s: %w", st.ID, cause)}
}

// sessionCrash is an adapter session that died or broke protocol (SPEC §5):
// its records are failed and the step fails, but the pool keeps draining —
// the next chunk's session may well succeed. Any other error out of a chunk
// is the runner's or the ledger's, and stops dispatch (#82).
type sessionCrash struct{ err error }

func (e *sessionCrash) Error() string { return e.err.Error() }
func (e *sessionCrash) Unwrap() error { return e.err }

// isBrokenPipe reports whether an error is just the adapter having closed its
// input.
func isBrokenPipe(err error) bool {
	if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "file already closed")
}

// chunkSize decides how many records one adapter session handles. AI steps take
// exactly batch_size (one invocation per batch, SPEC §9); everything else splits
// the work across the pool.
func chunkSize(st *planner.Step, n, conc int) int {
	if st.IsTraverse {
		// One parent per session (ADR-054): a child RECORD carries no parent
		// reference on the wire, so the session is the attribution.
		return 1
	}
	if st.IsDeliver {
		// One record per session (SPEC §8, ADR-060), so the dispatched event
		// committed before it names exactly what may be in flight.
		return 1
	}
	if st.Batch {
		if st.BatchSize > 0 {
			return st.BatchSize
		}
		return planner.DefaultBatchSize
	}
	size := (n + conc - 1) / conc
	if size < 1 {
		size = 1
	}
	if size > MaxChunk {
		size = MaxChunk
	}
	return size
}

func chunk(items []*item, size int) [][]*item {
	if size < 1 {
		size = 1
	}
	var out [][]*item
	for i := 0; i < len(items); i += size {
		end := i + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[i:end])
	}
	return out
}
