// Package engine consumes Triggers from integrations and drives them through
// dedup, attempt caps, kill switch, shadow mode, dispatch, and notifications.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/NodeSpy/conductor/internal/config"
	"github.com/NodeSpy/conductor/internal/connector"
	"github.com/NodeSpy/conductor/internal/controller"
	"github.com/NodeSpy/conductor/internal/core"
	"github.com/NodeSpy/conductor/internal/cost"
	"github.com/NodeSpy/conductor/internal/decider"
	"github.com/NodeSpy/conductor/internal/dispatch"
	"github.com/NodeSpy/conductor/internal/flow"
	"github.com/NodeSpy/conductor/internal/memory"
	"github.com/NodeSpy/conductor/internal/models"
	"github.com/NodeSpy/conductor/internal/notify"
	"github.com/NodeSpy/conductor/internal/secrets"
	"github.com/NodeSpy/conductor/internal/store"
	sdk "github.com/NodeSpy/conductor/pkg/plugin"
)

// *store.Store persists the broker's PR→session map; assert it here (engine
// imports both) so a drift in the SessionStore contract fails this build.
var _ controller.SessionStore = (*store.Store)(nil)

// Dispatcher runs a resolved request against a backend. *dispatch.Dispatcher
// satisfies it; tests inject fakes.
type Dispatcher interface {
	Dispatch(context.Context, dispatch.Request) (dispatch.RunRef, error)
	// WaitForAgent blocks until a launched background agent goes idle (or the
	// timeout fires), so a concurrency slot frees only when its work is done.
	WaitForAgent(ctx context.Context, id string, timeout time.Duration)
	// HasLiveAgent reports whether any non-archived conductor agent is already
	// working or parked for this PR+kind (gates re-dispatch of live-gated kinds).
	HasLiveAgent(ctx context.Context, prKey, kind string) bool
	// Archive soft-deletes a finished agent + its conductor-created workspace.
	// Ledger-gated: it refuses any agent conductor did not launch.
	Archive(ctx context.Context, agentID string) error
	// AgentForDispatch resolves a done call's token-bound dispatch id to the
	// agent that dispatch launched ("" when unknown).
	AgentForDispatch(dispatchID string) string
	// DispatchInFlight reports whether conductor is still blocked on the
	// dispatch (its done defers to the step-boundary archive).
	DispatchInFlight(dispatchID string) bool
	// DeliverOutput hands a step.done-carried output (any JSON value) to the
	// waiting schema dispatch (validated against its schema). found=false:
	// nothing waiting.
	DeliverOutput(dispatchID string, output any) (found bool, err error)
}

// Notifier emits notifications. *notify.Notifier satisfies it.
type Notifier interface {
	Emit(context.Context, string, core.Trigger, string)
}

// Store is the persistence surface the engine needs. *store.Store satisfies it.
type Store interface {
	GC() (int, error)
	Touch(key string)
	Delete(key string) error
	LastSignature(key, kind string) string
	Attempts(key, kind, head string) int
	RetryReady(key, kind, head string, soft int, base time.Duration, factor int, max time.Duration) (bool, time.Duration)
	Record(key, kind, sig, head string) error
	RecordAttempt(key, kind, head string) error
	MarkStuck(key, kind, head string) error
	IsStuck(key, kind, head string) bool
	LastCommentID(key, kind string) int64
	AdvanceCommentID(key, kind string, id int64) error
	Audit(entry map[string]any)
	// Workflow-run persistence, so multi-step workflows resume across restarts.
	PutRun(r store.WorkflowRun) error
	DeleteRun(id string) error
	PendingRuns() []store.WorkflowRun
	// Execution history (#36 §20): the recorded run a user-driven retry
	// rehydrates. The verified read checks the record's HMAC — retry must
	// never trust a record modified on disk (#36 review M8).
	GetHistory(id string) (store.RunHistory, bool)
	GetHistoryVerified(id string) (store.RunHistory, error)
	// Outcome-learning state (#36 §18): engagements awaiting a terminal
	// signal, and the per-agent counters behind guidance tuning.
	// The engagement store keys on an opaque TARGET KEY the caller supplies
	// — core.Trigger.Key(), which namespaces a target the event's sender
	// chose away from a real one. It used to key on a raw repo#number, so a
	// forged trigger consumed and mutated a real dispatch's record.
	RecordEngagement(key string, e store.Engagement)
	TakeEngagements(key string) []store.Engagement
	PeekEngagements(key string) []store.Engagement
	MarkCIFailure(key, head string) bool
	LastCIFailureAt(key string) time.Time
	BumpOutcome(key, outcome string)
	OutcomeStats(key string) map[string]int
}

// Engine is the central work loop.
type Engine struct {
	// started is when this engine was built: history records "running" from
	// before it belong to a process that is gone.
	started time.Time
	cfg     *config.Config
	store   Store
	disp    Dispatcher
	// owner maps a live agent id → the runner that dispatched it, so
	// archive_when_done closes the session on the transport that opened it
	// rather than always on paseo. See archiveAgent.
	ownerMu sync.Mutex
	owner   map[string]Dispatcher
	// byDispatch maps a dispatch id → the non-paseo runner it went to, from
	// before the runner starts: an agent's step.done names only its
	// dispatch, and must resolve on the transport that launched it.
	byDispatch  map[string]Dispatcher
	controllers *controller.Registry // resolves which controller runs each agent
	broker      *controller.Broker   // owns one live session per PR (interactive hand-off); nil = disabled
	notif       Notifier
	author      dispatch.Author
	invokeVerb  func(ctx context.Context, instance, verb string, opts map[string]any) (map[string]any, error)
	log         func(string, ...any)
	hold        *dispatch.HoldSet       // agent ids handed off to the user; the reaper never touches these
	liveHOMu    sync.Mutex              // guards liveHO
	liveHO      map[string]*liveHandoff // open interactive hand-offs by agent id (handoff.done + idle timer act through this)
	affinity    *controller.Affinity    // keyed live sessions (session:); nil = every dispatch fresh
	pausePath   string                  // control file; present = paused (toggled by pause/resume, no restart)
	ch          chan core.Trigger
	secrets     *secrets.Resolver         // redacts argv/errors/output tails on audit + log surfaces
	sem         *slots                    // concurrent-agent cap; nil = unlimited
	held        heldLevel                 // cursor-carrying level events the live gate skipped; see heldlevel.go
	groupWarn   sync.Map                  // FlowRefs whose group key already failed once (log once, not per event)
	runWait     sync.Map                  // "key|run id" → last in-progress status logged (a fail-fast matrix emits dozens of failing_checks per run)
	earlyDone   sync.Map                  // dispatch id → step.done reason, for a done that arrived while its dispatch was in flight (consumed at the step boundary)
	queuedMu    sync.Mutex                // guards queued
	queued      map[string]core.Trigger   // flow runs waiting for a slot, by queuedFlowKey → newest trigger
	queuedRec   map[string]bool           // queued runs whose record is persisted (guarded by queuedMu); see putQueuedRun
	queuedNext  map[string][]core.Trigger // other events for a waiting run's flow+target, oldest first (guarded by queuedMu); see coalesceQueued
	inflight    map[string]int            // flow runs queued or running, by inFlightKey (guarded by queuedMu); see trackInFlight
	runCaps     runCaps                   // policy.concurrency.max_runs pools, per scope
	closedAt    map[string]time.Time      // PR key → when its _closed arrived (guarded by queuedMu); see closedSince
	// targetRuns: live bound runs per target key, cancelled when it closes;
	// dispatchTargets: dispatch id → its target, for the push gate (both
	// guarded by queuedMu; see targetstop.go).
	targetRuns      map[string]map[*targetRun]struct{}
	dispatchTargets map[string]dispatchTarget
	baseCtx         context.Context // the Run loop's ctx; ties ctx-less entry points (batch flush) to shutdown

	// flow runs connectors-model triggers (actions carrying a FlowRef);
	// grouper batches their grouped events. nil when the config has no
	// connectors — the legacy path is then the only path.
	flow       *flow.Runner
	grouper    *flow.Grouper
	connectors *connector.Registry
	// gitMem: the git fetch state of an engine whose store keeps none
	// (gitfetch.go).
	gitMem gitMem

	budgetMu  sync.Mutex  // guards agentDisp (rolling agent-dispatch timestamps)
	agentDisp []time.Time // agent-dispatch times in the last hour (runaway budget)
	spendMu   sync.Mutex  // makes budget check + reservation one atomic step (#36 review H7)

	// meter is the rolling-window token/$ spend ledger behind the hard
	// budget caps (#36 §14) — in-memory like agentDisp; the audit's
	// agent_usage rows are the durable record.
	meter *cost.Meter
	// modelResolver walks the fleet ladder (design §2.3) per dispatch. nil
	// = no model layer: every dispatch bare-launches.
	modelResolver *models.Resolver
	// deciders are the decision runtimes (runtime plugins declaring decision
	// Protocols): decide: steps reach them natively, agent steps never.
	deciders decider.Set
	// unsupported remembers models a provider refused at run time; dispatchAgent
	// marks + re-resolves through it (the resolver's Excluded hook reads it).
	unsupported *models.UnsupportedCache

	// deferMu guards deferCounts: how many times process() has re-scheduled
	// ONE (target, kind#variant, reason) after a rate_limited/not_ready
	// credential mint or remediation call, so the bound (maxDeferredReemits)
	// applies per occurrence rather than globally. See deferAndReemit.
	deferMu     sync.Mutex
	deferCounts map[string]int
}

// hasLiveAgentFor asks the controller that would actually RUN this work
// whether an agent for this PR+kind is already open.
//
// It used to ask e.disp — the paseo dispatcher — unconditionally, so on
// every other transport the answer came from a tracker that had never seen
// the dispatch and was always "no". A second review event for an in-flight
// PR then spawned a duplicate agent against the same worktree. (The other
// half of that bug was every non-paseo Runner() returning a FRESH tracker
// per call; see controller.runnerMemo.)
//
// It falls back to e.disp when the controller cannot be resolved or has no
// runner: an unanswerable question should not silently become "yes" and
// block the work.
func (e *Engine) hasLiveAgentFor(ctx context.Context, act config.Action, key, kind string) bool {
	profile, _ := e.actionProfile(act.Agent)
	if act.Backend != "" {
		profile.Runtime = act.Backend
	}
	if r, err := e.runnerFor(profile); err == nil && r != nil {
		if lr, ok := r.(interface {
			HasLiveAgent(context.Context, string, string) bool
		}); ok {
			return lr.HasLiveAgent(ctx, key, kind)
		}
	}
	return e.disp.HasLiveAgent(ctx, key, kind)
}

// overAgentBudget prunes agent-dispatch timestamps older than an hour and reports
// whether the last hour already has max dispatches.
func (e *Engine) overAgentBudget(max int) bool {
	cut := time.Now().Add(-time.Hour)
	e.budgetMu.Lock()
	defer e.budgetMu.Unlock()
	kept := e.agentDisp[:0]
	for _, t := range e.agentDisp {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	e.agentDisp = kept
	return len(e.agentDisp) >= max
}

// recordAgentDispatch stamps an agent dispatch into the rolling budget window.
func (e *Engine) recordAgentDispatch() {
	e.budgetMu.Lock()
	e.agentDisp = append(e.agentDisp, time.Now())
	e.budgetMu.Unlock()
}

// Options configure an Engine.
type Options struct {
	Config   *config.Config
	Store    Store
	Dispatch Dispatcher
	// Controllers resolves which controller runs each agent (explicit
	// `controller:` → default:true → built-in paseo). nil builds a registry from
	// Config.Controllers with Dispatch as the built-in paseo runner — so with no
	// `controllers:` block every agent dispatches through paseo, unchanged.
	Controllers *controller.Registry
	// Broker owns one live agent session per PR so an interactive hand-off survives
	// a conductor restart and follow-ups funnel to the live session instead of a
	// duplicate agent. nil disables it — the interactive hand-off then stays
	// paseo-native (you drive the agent in paseo, as before).
	Broker   *controller.Broker
	Notifier Notifier
	Author   dispatch.Author
	// InvokeVerb invokes a verb on a configured connector instance with that
	// instance's credentials: how the engine carries out what an event's
	// semantics DECLARE (a remediation's status check and action). nil: no
	// declared remediation runs, and the fixer is dispatched straight away.
	InvokeVerb func(ctx context.Context, instance, verb string, opts map[string]any) (map[string]any, error)
	// Hold is the shared "never reap" set for interactive hand-off agents; the
	// engine registers a background step's agent id here at launch and the reaper
	// skips it. nil disables the explicit hold (falls back to label/marker signals).
	Hold *dispatch.HoldSet
	// Affinity is the session-affinity registry (agents whose profile carries a
	// session: block get one live session per rendered key, shared across
	// triggers). nil disables affinity — every dispatch stays fresh.
	Affinity *controller.Affinity
	// Secrets redacts tracked secret values from the engine's audit entries
	// and output-tail log lines (nil = passthrough; legacy configs).
	Secrets *secrets.Resolver
	// PausePath is a control file whose presence pauses dispatch (toggled by the
	// pause/resume commands without a restart). Empty disables the runtime pause.
	PausePath string
	Log       func(string, ...any)
	// Flow runs connectors-model triggers; nil when the config has none. The
	// engine fills in its AgentServices (runtime resolution, tokens, guidance,
	// background hand-off) after construction.
	Flow *flow.Runner
	// Connectors is the built connector registry (ask-capable hand-off
	// resolution). nil without a connectors: block.
	Connectors *connector.Registry
}

// New builds an Engine.
func New(o Options) *Engine {
	log := o.Log
	if log == nil {
		log = func(string, ...any) {}
	}
	reg := o.Controllers
	if reg == nil {
		// Build the controller set from config, with the passed dispatcher as the
		// built-in paseo runner (and follow-up sender when it supports one). No
		// `controllers:` block → resolution always yields paseo, unchanged.
		var sender controller.Sender
		if s, ok := o.Dispatch.(controller.Sender); ok {
			sender = s
		}
		reg = controller.NewRegistry(o.Config.MergedControllers(), o.Config.DefaultRuntimeName(), o.Dispatch, sender)
	}
	e := &Engine{
		started: time.Now(),
		cfg:     o.Config, store: o.Store, disp: o.Dispatch, controllers: reg, notif: o.Notifier,
		owner: map[string]Dispatcher{},

		byDispatch: map[string]Dispatcher{},
		broker:     o.Broker,
		author:     o.Author, log: log,
		hold:        o.Hold,
		affinity:    o.Affinity,
		pausePath:   o.PausePath,
		secrets:     o.Secrets,
		ch:          make(chan core.Trigger, 256),
		meter:       cost.NewMeter(),
		deferCounts: map[string]int{},
	}
	if cap := o.Config.AgentCap(); cap > 0 {
		e.sem = newSlots(cap)
	}
	e.invokeVerb = o.InvokeVerb
	if e.invokeVerb == nil && o.Connectors != nil {
		// The configured instances, with their own credentials and limits.
		reg := o.Connectors
		e.invokeVerb = func(ctx context.Context, instance, verb string, opts map[string]any) (map[string]any, error) {
			in, ok := reg.Get(instance)
			if !ok {
				return nil, fmt.Errorf("no connector instance %q", instance)
			}
			return in.Invoke(ctx, verb, opts)
		}
	}
	e.connectors = o.Connectors
	if o.Flow != nil {
		e.flow = o.Flow
		// The runner's agent/command steps dispatch through the engine's own
		// runtime resolution, tokens, and hand-off machinery.
		e.flow.Agents = e.flowAgentServices()
		e.flow.TargetClosed = e.dispatchTargetClosed
		e.grouper = flow.NewGrouper(nil, e.runBatch)
	}
	return e
}

// Emit enqueues a trigger for processing (non-blocking; drops if the queue is
// saturated, logging so it's visible).
func (e *Engine) Emit(ctx context.Context, t core.Trigger) {
	select {
	case e.ch <- t:
	default:
		e.log("%s queue full, dropping", tag(t))
	}
}

// Run processes triggers until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) error {
	e.baseCtx = ctx // grouper batch flushes (no ctx of their own) tie to shutdown
	if _, err := e.store.GC(); err != nil {
		e.log("engine: initial GC: %v", err)
	}
	go e.gcLoop(ctx)
	if e.affinity != nil {
		go e.affinity.Run(ctx, time.Minute) // idle_ttl / max_lifetime sweep
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case t := <-e.ch:
			e.process(ctx, t)
		}
	}
}

func (e *Engine) gcLoop(ctx context.Context) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := e.store.GC(); err == nil && n > 0 {
				e.log("engine: GC evicted %d records", n)
			}
		}
	}
}

// agentGuidance returns the house tone/format guidance appended to a dispatched
// agent's prompt. Guidance is *additive* (a stack) and entirely config-driven —
// conductor injects NO tone of its own. Layer 0 is the policy-resolved baseline
// (global → connector → trigger, stacked by MergePolicy), or the unfolded
// top-level agent_guidance (a config that never ran applyDefaults, e.g. a test).
// The step's own parts — carrying any extends: ancestor's, prepended during
// resolveExtends — stack on top as separate blocks. Nothing configured → no
// guidance block at all. A profile `guidance: { replace: … }` drops layer 0 and
// every inherited part; an explicit "" renders nothing (a deliberate disable).
func (e *Engine) agentGuidance(profile config.Step, pol config.Policy) string {
	spec := profile.Guidance
	replace := spec != nil && spec.Replace

	var parts []string
	if !replace {
		switch {
		case pol.Guidance != nil:
			parts = append(parts, pol.Guidance.Parts...)
		case e.cfg.AgentGuidance != nil:
			parts = append(parts, *e.cfg.AgentGuidance)
		}
	}
	if spec != nil {
		parts = append(parts, spec.Parts...)
	}

	var b strings.Builder
	for _, p := range parts {
		b.WriteString(wrapGuidance(p)) // empty parts render nothing
	}
	// The skill blurb (#36 §12) rides the same append path, opted in by the
	// profile's skill: block. The whole guidance is redactor-filtered — an
	// injected prompt section must never carry a tracked secret value.
	return e.redact(b.String() + e.skillGuidance(profile))
}

// skillGuidance tells a skill-enabled agent what its conductor tools are and
// how to use them: verbs first (the credential never enters the session),
// the broker only as a last resort. "" for profiles without skill: — and for
// profiles on a runtime that cannot carry the MCP tools (#123): promising an
// agent tools it doesn't have just makes it fail; `conductor validate` warns
// the operator instead.
//
// The grant advertised here is the EFFECTIVE policy the dispatch token is
// minted with (dispatch.EffectiveSkillPolicy): the step's own skill: block plus
// handoff.done when the step is an interactive hand-off (Background). Deriving
// the card from the same function as the token keeps them from drifting — a
// background hand-off is told (HandoffGuidance) to call handoff.done, so its
// card must list it even when the step wrote no skill: block of its own.
func (e *Engine) skillGuidance(profile config.Step) string {
	// The card rides the CONFIGURED grant. Every token also carries the
	// auto-granted step.done, but a plain foreground step is NOT told about it
	// in the prompt: conductor archives it at the step boundary anyway, and
	// advertising a verb (or any extra instruction) to a schema-carrying step
	// derails its structured output — the failure that retired HoldGuidance and
	// broke every pr-review-team reviewer on v0.50.0. A hand-off's card keeps
	// handoff.done/step.done: releasing itself is part of its contract.
	if profile.Skill == nil && !profile.Background {
		return ""
	}
	eff := dispatch.EffectiveSkillPolicy(profile.Skill, profile.Background)
	sk := &eff
	// Nothing to advertise: no verbs granted and no broker access. A non-hand-off
	// step with no skill: block lands here (same "" as before); a hand-off always
	// has at least handoff.done, so it never does.
	if len(sk.Verbs) == 0 && sk.SecretsVia != "broker" {
		return ""
	}
	_, mode := e.cfg.SkillDelivery(profile)
	switch mode {
	case config.SkillModeMCP:
		return wrapGuidance(e.skillGuidanceMCP(sk))
	case config.SkillModeCLI:
		return wrapGuidance(e.skillGuidanceCLI(sk))
	default:
		return "" // SkillModeNone: the surface can't reach this agent
	}
}

// skillGuidanceMCP is the blurb for runtimes that carry the tool server as MCP
// tools (ACP/opencode). Layer 0 only: the granted verbs arrive as native tool
// schemas (SkillVerbCatalog, rendered from the same registry entries the CLI
// card uses), so repeating them as prompt text would be redundant tokens.
func (e *Engine) skillGuidanceMCP(sk *config.SkillPolicy) string {
	var b strings.Builder
	if len(sk.Verbs) > 0 {
		b.WriteString(flow.CapabilityPreamble(false))
	} else {
		b.WriteString("Conductor tools are available on this session.")
	}
	if sk.SecretsVia == "broker" && len(sk.AllowSecrets) > 0 {
		b.WriteString(fmt.Sprintf(" If a raw tool you must run itself needs a credential, request it via secret_issue/secret_redeem (allowed: %s) — grants are single-use, expire in about a minute, and every step is audited. Use the value immediately for the one action that needs it; never echo it, store it, or write it to disk.",
			strings.Join(sk.AllowSecrets, ", ")))
	}
	b.WriteString(" Values that render as «secret:…» are opaque handles — pass them through unchanged; they only resolve inside conductor.")
	return b.String()
}

// skillGuidanceCLI is the blurb for local runtimes with no MCP surface
// (paseo, agent-deck, cli): the agent shells the `conductor` CLI.
//
// Layer 0 (the generated mechanics preamble) plus Layer 1 (the CAPABILITY
// CARD — the granted verbs with their options and call form, rendered from
// the verb registry). The card is what lets a workflow prompt drop to intent
// instead of hand-coding `conductor call <verb> --<opt> '<json>'`, and it
// updates itself when a verb's signature changes.
//
// The card is scoped to exactly the grant and comes from the same resolution
// as `conductor discover` and enforcement, so it can never promise a verb the
// daemon would refuse. With no flow runner wired (no connectors), there is no
// registry to render and the agent gets the discovery command instead.
func (e *Engine) skillGuidanceCLI(sk *config.SkillPolicy) string {
	var b strings.Builder
	b.WriteString("Conductor is available on this machine via the `conductor` CLI (endpoint + a scoped token are already in your environment). ")
	b.WriteString(flow.CapabilityPreamble(true))
	b.WriteString(" `conductor memory recall|remember` is your shared memory.")
	if card := e.capabilityCard(sk); card != "" {
		b.WriteString("\n\n")
		b.WriteString(card)
	}
	if sk.SecretsVia == "broker" && len(sk.AllowSecrets) > 0 {
		b.WriteString(fmt.Sprintf(" If a raw tool you run yourself genuinely needs a credential, `conductor secret <name>` mints a single-use, ~1-minute, audited value (allowed: %s) — use it immediately for that one action; never echo, store, or write it to disk.",
			strings.Join(sk.AllowSecrets, ", ")))
	}
	return b.String()
}

// capabilityCard renders the granted verbs for a CLI-transport agent ("" when
// the grant admits nothing, or when no registry is wired).
func (e *Engine) capabilityCard(sk *config.SkillPolicy) string {
	if e.flow == nil || sk == nil || len(sk.Verbs) == 0 {
		return ""
	}
	return e.flow.CapabilityCard(sk.Verbs)
}

// dispatchAgent routes one request through session affinity when the profile
// keeps keyed sessions (a follow-up to the bound live session, or a fresh
// spawn that binds), and falls through to the plain runner otherwise —
// including for session: profiles on runtimes without session persistence
// (one-shot/cli), which stay fresh-per-event and lean on shared memory.
func (e *Engine) dispatchAgent(ctx context.Context, runner Dispatcher, req dispatch.Request) (dispatch.RunRef, error) {
	e.rememberDispatch(req.DispatchID, runner)
	e.noteDispatchTarget(ctx, req.DispatchID, req.Trigger)
	// A detach launch is always a fresh, unbound agent: it never joins a
	// runtime's session pool (that would deliver its prompt to a live
	// conductor-held session, or bind the new agent to one).
	if e.affinity != nil && !req.Step.Detach {
		if ref, handled, err := e.affinity.Dispatch(ctx, runner, req); handled {
			e.rememberDispatcher(ref.AgentID, runner)
			return ref, err
		}
	}
	ref, err := runner.Dispatch(ctx, req)
	// FLEET FALLBACK. A model the provider refuses outright (client too old for
	// a freshly released model, deprecated/unknown model — dispatch classifies
	// these as ErrModelUnsupported) is marked in the unsupported cache and the
	// step re-resolves: the resolver skips marked models, so the dispatch walks
	// down the fleet to the newest model that actually runs. Marks expire
	// (models.UnsupportedTTL), so after the operator updates the client the
	// fleet climbs back to the newest model on its own.
	for tries := 0; err != nil && errors.Is(err, dispatch.ErrModelUnsupported) &&
		e.unsupported != nil && req.Model != "" && tries < 4; tries++ {
		e.unsupported.Mark("", req.Model)
		e.log("model %q refused by the runtime — %v; falling back through the fleet", req.Model, err)
		e.store.Audit(map[string]any{"event": "model_unsupported", "model": req.Model,
			"step": req.Step.Name, "error": err.Error()})
		m2, _, p2 := e.resolveModel(ctx, req.Step)
		if m2 == "" || m2 == req.Model {
			break // fleet exhausted (or bare) — surface the typed error as-is
		}
		req.Model, req.Provider = m2, p2
		ref, err = runner.Dispatch(ctx, req)
	}
	e.rememberDispatcher(ref.AgentID, runner)
	return ref, err
}

// rememberDispatcher records which runner opened an agent so archiving can
// reach it later. Every agent dispatch funnels through dispatchAgent, which
// makes this the one place the association is knowable.
func (e *Engine) rememberDispatcher(agentID string, runner Dispatcher) {
	// A paseo-dispatched agent needs no record: archiveAgent's fallback is
	// e.disp, which is already the right answer for it. Skipping those keeps
	// the table to the non-paseo minority it exists for.
	if agentID == "" || runner == nil || runner == e.disp {
		return
	}
	e.ownerMu.Lock()
	defer e.ownerMu.Unlock()
	// Entries are dropped on archive, but an agent that is never archived
	// (reaped by its transport, or lost to a crash) would linger. Bound the
	// table: evicting only costs the fallback path, which is the behaviour
	// this whole record replaced, so an over-long-lived agent degrades to
	// exactly what it did before rather than to a leak.
	if len(e.owner) >= maxTrackedOwners {
		for k := range e.owner {
			delete(e.owner, k)
			if len(e.owner) < maxTrackedOwners {
				break
			}
		}
	}
	e.owner[agentID] = runner
}

// rememberDispatch records the non-paseo runner a dispatch went to (bounded
// like the owner table; an evicted entry falls back to the paseo
// dispatcher, the old behaviour).
func (e *Engine) rememberDispatch(dispatchID string, runner Dispatcher) {
	if dispatchID == "" || runner == nil || runner == e.disp {
		return
	}
	e.ownerMu.Lock()
	defer e.ownerMu.Unlock()
	if len(e.byDispatch) >= maxTrackedOwners {
		for k := range e.byDispatch {
			delete(e.byDispatch, k)
			if len(e.byDispatch) < maxTrackedOwners {
				break
			}
		}
	}
	e.byDispatch[dispatchID] = runner
}

// dispatcherFor is the runner a dispatch went to (the paseo dispatcher when
// it is not a recorded non-paseo one).
func (e *Engine) dispatcherFor(dispatchID string) Dispatcher {
	e.ownerMu.Lock()
	defer e.ownerMu.Unlock()
	if r := e.byDispatch[dispatchID]; r != nil {
		return r
	}
	return e.disp
}

// maxTrackedOwners caps the agent→runner table. Far above any plausible count
// of concurrently-live non-paseo sessions; it exists so a pathological daemon
// uptime can't grow the map without limit.
const maxTrackedOwners = 4096

// archiveAgent closes a finished agent through the runner that OPENED it.
//
// Both archive sites used to call e.disp.Archive — the paseo dispatcher —
// regardless of which transport actually ran the step. On ACP, opencode and
// the CLI recipes that meant `archive_when_done: true` closed nothing: the
// session stayed open and its subprocess stayed resident until the transport
// idled it out on its own, if it ever did. Archiving through the recorded
// owner is what makes the flag mean the same thing on every transport.
//
// Falls back to e.disp for an id we have no record of (a session adopted
// across a daemon restart, say) — the old behaviour, which is right for the
// paseo-dispatched majority and harmless elsewhere.
func (e *Engine) archiveAgent(ctx context.Context, agentID string) error {
	if agentID == "" {
		return nil
	}
	e.ownerMu.Lock()
	runner := e.owner[agentID]
	delete(e.owner, agentID)
	e.ownerMu.Unlock()
	if a, ok := runner.(interface {
		Archive(context.Context, string) error
	}); ok {
		return a.Archive(ctx, agentID)
	}
	return e.disp.Archive(ctx, agentID)
}

// affinityOwns reports whether an agent id is a bound keyed session — the
// archive paths must not tear a shared session down after one step.
func (e *Engine) affinityOwns(agentID string) bool { return e.affinity.Owns(agentID) }

// memoryFacts builds the facts a step's memory scope keys render over
// (memory.ScopeFacts) from the template data the step's prompt sees — nil on
// a path with none, which leaves the trigger's own facts.
func (e *Engine) memoryFacts(data map[string]any, t core.Trigger, workflow, identity string) map[string]any {
	if e.flow != nil {
		return e.flow.MemoryFacts(data, t, workflow, identity)
	}
	return memory.ScopeFacts(data, t, workflow, identity, nil)
}

// memoryPrompt renders the opt-in shared-memory section for a dispatched
// agent — the same append path as agentGuidance. A profile without
// `memory:` (or with memory unconfigured) gets "" — no token cost. facts are
// the step's (memoryFacts); nil builds them from the trigger alone.
func (e *Engine) memoryPrompt(identity string, step config.Step, t core.Trigger, workflow string, facts map[string]any) string {
	sel := step.Memory
	if sel == nil || !sel.Enabled {
		return ""
	}
	m := memory.Active()
	if m == nil {
		return ""
	}
	// The engine supplies the run's context keys as a CONVENTION; the memory
	// core never interprets them (design §2).
	// OwnRepo, not the raw target: a forged webhook repo must not pull
	// another repo's memories into this agent's prompt, which is both a
	// cross-tenant READ and a prompt-injection vector (the recalled text goes
	// straight into the model's context).
	repo := t.OwnRepo()
	keys := memory.ContextKeys(repo, workflow, identity)
	if facts == nil {
		facts = e.memoryFacts(nil, t, workflow, identity)
	}
	// Written keys are templates over the step's facts (memory.RenderScopeKey);
	// one that reads a fact this run has no value for is dropped.
	scopes := memory.RenderScopeKeys(sel.Scopes, facts)
	if len(sel.Scopes) > 0 && len(scopes) == 0 {
		// Every explicit key read a fact this run cannot fill
		// (`standard:{{.repo}}` with no repo). The step asked for those keys
		// and none apply; falling back to the defaults would recall what it
		// chose not to.
		keys = nil
	}
	f := memory.Filter{
		Scopes: scopes,
		Extra:  memory.RenderScopeKeys(sel.ExtraScopes, facts),
		Tags:   sel.Tags, Limit: sel.Limit,
	}
	return m.PromptSection(f, keys)
}

// harvestMemory applies the memory output contract to a finished agent's
// output (see memory.HarvestOutput): best-effort, audited, never a failure.
func (e *Engine) harvestMemory(t core.Trigger, agent, runID, output string, step config.Step, facts map[string]any) {
	sel := step.Memory
	m := memory.Active()
	if m == nil || strings.TrimSpace(output) == "" {
		return
	}
	// Writing is opt-in per STEP, exactly like reading (memoryPrompt): only a
	// step whose memory: is enabled may harvest its output into the shared
	// store. Otherwise any dispatched agent — including one an untrusted
	// event steered — could poison shared memory through its output contract
	// without the operator ever granting it memory access (#57 M8).
	if sel == nil || !sel.Enabled {
		return
	}
	src := memory.Source{Step: agent, Run: runID, Trigger: t.Kind, Repo: t.Target.Repo,
		TargetTrusted: t.TargetTrusted}
	// A step whose skill grant lists the scopes memory.remember may write
	// is held to that list here too: the output contract is the same write
	// by another route (flow.StepMemoryGrant).
	if facts == nil {
		facts = e.memoryFacts(nil, t, "", agent)
	}
	grant := flow.StepMemoryGrant(step.Skill, "remember", facts)
	entries, err := m.HarvestOutputGranted(output, src, grant)
	if err != nil {
		e.log("%s memory output contract: %v", tag(t), err)
		e.store.Audit(map[string]any{"event": "memory_remember", "via": "output", "outcome": "failed",
			"repo": t.Target.Repo, "number": t.Target.Number, "kind": t.Kind, "agent": agent, "error": err.Error()})
		return
	}
	for _, en := range entries {
		e.store.Audit(map[string]any{"event": "memory_remember", "via": "output", "outcome": "ok",
			"repo": t.Target.Repo, "number": t.Target.Number, "kind": t.Kind, "agent": agent,
			"id": en.ID, "scope": en.Scope})
	}
}

// retryWhileDeferred re-runs a step while its output still signals "not ready"
// (matches rp.WhileOutputMatches) — e.g. critique deferring on pending CI — polling
// every rp.RetryInterval() up to rp.RetryTimeout(), then giving up (the sweep is the
// backstop). Returns the last RunRef. Only meaningful for a step that exited cleanly
// but reported it isn't done; a hard error is handled by the caller.
func (e *Engine) retryWhileDeferred(ctx context.Context, req dispatch.Request, ref dispatch.RunRef, rp *config.StepRetry) dispatch.RunRef {
	if rp == nil || rp.WhileOutputMatches == "" {
		return ref
	}
	re, err := regexp.Compile(rp.WhileOutputMatches)
	if err != nil {
		e.log("%s step retry: bad while_output_matches %q: %v — not retrying", tag(req.Trigger), rp.WhileOutputMatches, err)
		return ref
	}
	if !re.MatchString(ref.Output) {
		return ref // already ready
	}
	interval, timeout := rp.RetryInterval(), rp.RetryTimeout()
	deadline := time.Now().Add(timeout)
	e.log("%s step deferred (matches %q) — releasing its slot and retrying every %s for up to %s", tag(req.Trigger), rp.WhileOutputMatches, interval, timeout)
	for {
		if time.Now().After(deadline) {
			e.log("%s step still deferred after %s — giving up (sweep will retry)", tag(req.Trigger), timeout)
			return ref // still holding the slot
		}
		// Free the concurrency slot while we idle so a deferred step (just waiting on
		// CI) doesn't tie up capacity, then queue for one again before re-running. On
		// ctx cancel (shutdown) we return without re-acquiring — the workflow goroutine
		// is being torn down, so the slot accounting no longer matters.
		e.release()
		select {
		case <-ctx.Done():
			return ref
		case <-time.After(interval):
		}
		if !e.acquire(ctx) {
			return ref // cancelled while queued (shutdown)
		}
		r2, err := e.disp.Dispatch(ctx, req)
		if err != nil {
			return r2 // surface the error to the caller's normal handling (slot held)
		}
		ref = r2
		if !re.MatchString(ref.Output) {
			e.log("%s step retry cleared — ready", tag(req.Trigger))
			return ref // slot held
		}
	}
}

// wrapGuidance renders guidance text as its own prompt block, or "" if empty.
func wrapGuidance(t string) string {
	if t = strings.TrimSpace(t); t == "" {
		return ""
	}
	return "\n\n---\n" + t
}

// isPaused reports whether the runtime pause control file is present.
func (e *Engine) isPaused() bool {
	if e.pausePath == "" {
		return false
	}
	_, err := os.Stat(e.pausePath)
	return err == nil
}

// triggerHasLabel reports whether the target's labels (the fact its event
// declares as labels) include label, case-insensitively.
func triggerHasLabel(t core.Trigger, label string) bool {
	for _, l := range t.TargetLabels() {
		if strings.EqualFold(l, label) {
			return true
		}
	}
	return false
}

func (e *Engine) process(ctx context.Context, t core.Trigger) {
	key := t.Key()

	// Session-affinity end_on: an eviction event (pr_closed/merged) ends the
	// matching keyed session before any gate can drop the trigger.
	e.affinity.ObserveEvent(ctx, t)

	// The outcome loop (#36 §18) reads merge/close/revert/CI facts off the
	// trigger before any gate can drop it.
	e.observeOutcomeSignals(ctx, t)

	// Terminal state (the event declares closes_target): drop dedup record,
	// stop the runs bound to the target. The event itself dispatches nothing
	// — unless the plugin routed it to a trigger explicitly `on:` it, which
	// then runs like any other (after the housekeeping, so it is not stopped).
	if t.ClosesTarget() {
		_ = e.store.Delete(key)
		runs := e.markClosed(key)
		e.markRunsClosed(key)
		e.dropHeld(key)
		e.log("%s closed; dropped state", tag(t))
		e.stopFixers(ctx, t, runs)
		if t.Action == nil {
			return
		}
	}

	// Runtime pause (a control file toggled by `pause`/`resume` without a
	// restart) is the fleet-wide kill switch — there is deliberately no
	// config-level `enabled` (see Policy.Shadow's doc comment).
	if e.isPaused() {
		e.log("%s skipped — conductor is paused", tag(t))
		return
	}
	// Per-PR/issue opt-out: a label on the object (e.g. `conductor:off`) parks
	// it. The fleet-wide default lives at `policy.pause_label`; a connector/
	// trigger-scoped one is checked again, more specifically, in processFlow.
	if pl := e.cfg.GlobalPauseLabel(); pl != "" && triggerHasLabel(t, pl) {
		e.log("%s skipped — carries pause label %q", tag(t), pl)
		return
	}
	e.store.Touch(key)

	act, ok := t.Action.(config.Action)
	if !ok || !act.IsEnabled() {
		return
	}
	head := t.Target.HeadSHA

	// Comment high-water mark: a new_comment for a comment id at or below the mark
	// was already handled (webhook or a prior sweep) — skip it. This is what lets the
	// sweep re-list recent comments to recover missed ones without re-dispatching
	// old ones (the single-slot dedup can't distinguish them). The mark advances on
	// a successful new_comment dispatch below. It's kept per comment kind: issue
	// (conversation) and review (inline) comments are separate id sequences.
	//
	// Connectors-model triggers additionally key the mark PER VARIANT: several
	// independent triggers may listen to the same comment event (one grouped,
	// one not), and the first to advance a shared mark would starve its
	// siblings of the very same comment. Legacy state is untouched (legacy
	// actions keep the bare kind key, honoring existing state.json).
	//
	// A changes_requested that carries a comment_id (a review's highest
	// inline comment, or the highest of the unresolved threads a sweep found)
	// is gated the same way, on a mark of its own: that is what dispatches a
	// review ONCE — a later sweep still seeing its threads unresolved (or a
	// reviewer editing the review) re-derives the same comments, at or below
	// the mark, while a new review's comments are above it.
	if !t.Force {
		if id, _, ok := t.Cursor(); ok && id <= e.store.LastCommentID(key, cursorMarkKey(t)) {
			return
		}
	}
	if t.Force {
		e.log("%s forced — bypassing dedup/liveness/backoff gates", tag(t))
	}

	// Dedup/attempt state is keyed per action variant so two variants of a kind on
	// the same PR/head don't collide. An unnamed (single) action keeps the bare
	// `kind` key, so existing state.json is honored with no migration.
	dkind := t.Kind
	if t.Variant != "" {
		dkind = t.Kind + "#" + t.Variant
	}

	// A declared remediation (the event's `remediate` semantic, enabled per
	// trigger by the option it names): before dispatching a fixer, wait for
	// the event's run to finish, then try the plugin's own remedy (a CI
	// rerun) up to its budget per revision. Only for a target the platform
	// assigned: the remedy spends the instance's credentials.
	if rem := t.Semantics().Remediate; rem != nil && act.FlakyRerun.Enabled && t.OwnRepo() != "" && e.invokeVerb != nil {
		if run := t.Context[rem.Run]; run != nil && toInt64(run) != 0 {
			if handled := e.remediate(ctx, t, rem, act, key, head, run); handled {
				return
			}
		}
	}

	// Gate. Most kinds dedup on the acted signature (act once per state). But a
	// review's "done" is external — you submitted, so you're no longer a requested
	// reviewer — not "we launched something once." For those, gate on whether a
	// conductor agent for this PR is already working/parked instead of a permanent
	// dedup flag, so a still-pending review keeps coming back until you do it.
	liveGate := t.LevelTriggered()
	if t.Force {
		// Forced: skip the dedup / liveness gates entirely and dispatch below.
	} else if liveGate {
		// A review workflow shouldn't re-run while its agent is parked for you.
		// That holds for both workflow shapes: legacy Steps and a connectors-model
		// flow (FlowRef, no Steps) — skipping flows here let every sweep launch
		// another review agent on a PR whose first review was still parked.
		// Single-action fixers instead fall through to dispatch, which queues new
		// work to the agent already on this PR (or spawns one) — see paseo.go.
		if (len(act.Steps) > 0 || act.FlowRef != "") && e.liveFor(ctx, t, act, key) {
			// Exception: a review re-request on a NEW head. If we've never dispatched
			// review_requested at the current head, the parked agent is reviewing stale
			// code — re-engage on the new head instead of being blocked indefinitely by
			// it. A same-head re-request (or a duplicate webhook delivery) has a recorded
			// attempt at this head, so it's suppressed here: no double-fire, no re-review
			// of identical code.
			if t.RearmOnRevision() && head != "" && e.store.Attempts(key, dkind, head) == 0 {
				e.log("%s re-engaging — the target moved to a new revision %s (agent parked on an older one)", tag(t), short(head))
				// Retire the parked hand-off(s) first: re-engaging dispatches a
				// fresh review, and the old revision's draft must not sit beside it.
				if n := e.retireStaleHandoffs(ctx, t, key, "superseded by a review of "+short(head)); n > 0 {
					e.log("%s retired %d stale hand-off(s) parked on an older revision", tag(t), n)
				}
			} else {
				// An event naming new items (a cursor) is held and re-delivered
				// when the run ends; one that only re-reads a condition is
				// skipped, the next poll re-reads it (see heldlevel.go).
				if !e.holdLevel(ctx, t, act, key, dkind) {
					e.log("%s skipped — an agent is already working/parked for it", tag(t))
				}
				return
			}
		}
		// A live-gated kind never records "done" on dispatch — the source's poll
		// re-derives reality (still dirty? review pending?) and a held event is
		// re-delivered when the run ends, so culled/failed work isn't
		// abandoned. The backoff below bounds the retries.
	} else if t.Dedup != "" && e.store.LastSignature(key, dkind) == t.Dedup {
		return
	}

	// Past the soft threshold (max_attempts_per_head), gate retries behind a GROWING
	// backoff instead of a hard cap — a struggling (pr,kind,head) keeps getting
	// periodic retries with widening gaps (10m→30m→1h, then capped) rather than
	// being abandoned forever. Escalate once, when it first crosses the threshold. The cadence
	// and threshold come from the trigger's merged policy (scoped for flow
	// triggers, global otherwise); the constants are the defaults.
	pol := e.retryPolicyFor(act)
	soft := act.MaxAttemptsPerHead
	if soft == 0 && pol.MaxAttemptsPerHead != nil {
		soft = *pol.MaxAttemptsPerHead
	}
	if soft == 0 && !t.NoAttemptCap() {
		soft = defaultMaxAttempts
	}
	base, max := retryBackoffBase, retryBackoffMax
	if pol.Backoff != nil {
		if d := pol.Backoff.Base.D(); d > 0 {
			base = d
		}
		if d := pol.Backoff.Max.D(); d > 0 {
			max = d
		}
	}
	if soft > 0 && !t.Force {
		n := e.store.Attempts(key, dkind, head)
		// PARK: once already parked, or once the attempts pass the ceiling, stop
		// retrying this (pr,kind,head) entirely rather than backing off into the
		// void forever. Because attempt/park state is keyed "kind@head", a NEW
		// commit is a fresh key and auto-resumes. Escalate once when we park.
		if e.store.IsStuck(key, dkind, head) {
			e.log("%s parked — %d attempts at %s, awaiting new commits", tag(t), n, short(head))
			return
		}
		if n >= soft {
			if n >= parkAfter(soft) {
				_ = e.store.MarkStuck(key, dkind, head)
				e.notif.Emit(ctx, notify.EventEscalate, t,
					fmt.Sprintf("parked after %d tries at %s — no progress; needs a human or new commits", n, short(head)))
				e.log("%s parked after %d attempts at %s — no progress", tag(t), n, short(head))
				e.fireParkedHooks(ctx, t, act, head, n)
				return
			}
			if ready, wait := e.store.RetryReady(key, dkind, head, soft, base, retryBackoffFactor, max); !ready {
				e.log("%s in backoff — %d attempts at %s, next retry in ~%s",
					tag(t), n, short(head), wait.Round(time.Minute))
				return
			}
			if n == soft { // first time past the threshold and now eligible — say so, once
				// notif.Emit audits the escalate for status/report (no separate row here).
				e.notif.Emit(ctx, notify.EventEscalate, t,
					fmt.Sprintf("still failing after %d tries at %s — backing off", soft, short(head)))
			}
		}
	}

	// A connectors-model trigger: the generic gates above (kill switch,
	// pause, comment high-water mark, dedup, backoff) have all applied; the
	// flow runner owns steps/hooks/verbs from here.
	if act.FlowRef != "" {
		if e.flow == nil {
			e.log("%s flow trigger but no flow runner wired — dropping", tag(t))
			return
		}
		e.processFlow(ctx, t, act, key, dkind, head)
		return
	}

	// Resolve the step's behavior, tokens, shadow. A legacy (integrations:)
	// Action carries no behavior fields of its own, so `agent:` is where it
	// points at some: a STEP REFERENCE (`<workflow>/<step-id>`) naming a
	// step in the operator's own workflows. Anything else is a plain
	// attribution label and the dispatch runs on the policy baseline alone
	// — deny-by-default, so no Action inherits memory access or a skill
	// grant nobody wrote down. Either way `agent:` supplies the IDENTITY,
	// so a box's memory/session/outcome keys are unchanged.
	profile, identity := e.actionProfile(act.Agent)
	if act.Backend != "" {
		profile.Runtime = act.Backend
	}
	model, modelRuntime, modelProvider := e.resolveModel(ctx, profile)
	if modelRuntime != "" && profile.Runtime == "" {
		profile.Runtime = modelRuntime
	}
	creds, err := e.credentialsFor(ctx, t)
	if err != nil {
		if errors.Is(err, dispatch.ErrTargetClosed) {
			// target_gone (§1.11): its target is gone before this ever
			// became a run — a stop, not a failure, so it is audited as one
			// rather than as a dispatch failure.
			e.log("%s not dispatched — target gone", tag(t))
			e.store.Audit(map[string]any{"event": "workflow_stopped", "repo": t.Target.Repo,
				"number": t.Target.Number, "kind": t.Kind, "reason": "target closed"})
			return
		}
		// rate_limited/not_ready (§1.11): mint() never blocks this (the
		// engine's single dispatch) loop in a sleep. Re-emit t after the
		// error's own wait instead of treating it as a dispatch failure, so
		// every OTHER queued trigger keeps dispatching in the meantime.
		if e.deferAndReemit(ctx, t, "credential mint", err) {
			return
		}
		// Past the deferral point with a non-deferrable (or exhausted)
		// error: a later, unrelated rate_limited/not_ready answer for this
		// same (target, kind) gets its own full re-emit budget rather than
		// inheriting this one's count.
		e.clearDeferredFor(t, "credential mint")
		e.log("%s not dispatched — %v", tag(t), err)
		e.store.Audit(map[string]any{"event": "dispatch_failed", "repo": t.Target.Repo, "number": t.Target.Number,
			"kind": t.Kind, "error": e.redact(err.Error())})
		return
	}
	e.clearDeferredFor(t, "credential mint")
	if act.Type == "agent" {
		// No prompt of its own → act on the event itself (connector-neutral
		// event object), synthesized before the guidance stack. This legacy
		// single-action path is never a grouped batch (grouping is a flow
		// feature), so no group rides along.
		if act.Prompt == "" {
			act.Prompt = dispatch.EventPrompt(t, nil)
		}
		if act.Prompt != "" {
			act.Prompt += creds.Guidance
			act.Prompt += e.agentGuidance(profile, e.retryPolicyFor(act))
			act.Prompt += e.memoryPrompt(identity, profile, t, "", nil)
			// NOTE: no HoldGuidance here. A top-level single-action agent is an
			// autonomous fixer (new_comment/changes_requested/merge_conflict/
			// failing_checks/issue_matched) — it should make the best decision and
			// finish, not pose courtesy questions. Interactive "ask me" behavior is
			// reserved for review hand-offs (steps.go → HandoffGuidance on background
			// steps). A fixer that can't proceed just stops; live-gated kinds re-derive
			// via the sweep.
		}
	}
	shadow := e.cfg.GlobalShadow() || (act.Shadow != nil && *act.Shadow)

	// Multi-step workflow: record now (so it doesn't re-fire), take a slot as
	// backpressure, and run the steps in their own goroutine (releasing the slot
	// when the foreground steps finish) so the engine loop isn't blocked by them.
	if len(act.Steps) > 0 {
		if !shadow {
			if liveGate {
				// Live-gated kinds don't consume the permanent dedup (the sweep re-derives
				// them), but we DO mark the head we dispatched at, so a same-head re-request
				// or duplicate delivery is suppressed while a genuinely new head re-engages
				// (see the live-gate exception above).
				_ = e.store.RecordAttempt(key, dkind, head)
			} else { // shadow previews never record
				_ = e.store.Record(key, dkind, t.Dedup, head)
			}
		}
		e.notif.Emit(ctx, notify.EventDispatch, t, "workflow")
		e.log("%s workflow (%d steps%s)", tag(t), len(act.Steps), shadowNote(shadow))
		if !shadow && !e.acquire(ctx) {
			return
		}
		run := e.newRun(t, act, shadow)
		go func() {
			defer e.recoverDispatch(ctx, t, run, "workflow dispatch")
			if !shadow {
				defer e.redeliverHeld(key)
				defer e.release()
			}
			e.runSteps(ctx, run, t, act, creds, shadow)
		}()
		return
	}

	req := dispatch.Request{
		Trigger: t, Action: act, Step: profile, Identity: identity, Model: model, Provider: modelProvider,
		Credentials: creds,
		Author:      e.author, Shadow: shadow, CatchUp: t.CatchUp,
		ScopeFacts: e.memoryFacts(nil, t, "", identity),
	}

	// Resolve which controller runs this agent before taking a slot. Commands
	// aren't controller-selected (they're a local subprocess). For today's configs
	// this is the paseo dispatcher and `run` == e.disp — no behavior change.
	run := Dispatcher(e.disp)
	if act.Type == "agent" {
		r, rerr := e.runnerFor(profile)
		if rerr != nil {
			e.log("%s no runnable controller: %v", tag(t), rerr)
			e.notif.Emit(ctx, notify.EventEscalate, t, fmt.Sprintf("no runnable controller for agent %q: %v", act.Agent, rerr))
			if !shadow {
				_ = e.store.RecordAttempt(key, dkind, head)
			}
			return
		}
		run = r
	}

	// spendRes is the budget reservation an admitted agent dispatch holds
	// until its usage settles (or the dispatch never charges — cancelled).
	var spendRes *cost.Reservation
	// Coding agents are heavy and contend on a shared repo. Acquire a slot first
	// (this blocks the loop as backpressure when the cap is full), then hold it in
	// the background until the launched agent goes idle — so the cap bounds the
	// number of *running* agents. Commands (gh merge/update-branch, critique) are
	// cheap and ungated. Checks/record/notify stay synchronous either way.
	if act.Type == "agent" && !shadow {
		// Runaway guard: cap agent dispatches per rolling hour. Over budget → shed
		// (record an attempt so live-gated/backoff kinds re-run once the window frees;
		// commands stay ungated). Protects the box from a webhook flood or a sweep
		// misfire spinning up unbounded agents.
		if max := e.cfg.AgentsPerHour(); max > 0 && e.overAgentBudget(max) {
			e.log("%s agent budget reached (%d/hr) — shedding, will retry later", tag(t), max)
			_ = e.store.RecordAttempt(key, dkind, head) // so it isn't silently forgotten
			return
		}
		// Spend budget (#36 §14): same shed semantics as the count budget —
		// record the attempt, retry when the rolling window frees, notify.
		// An admitted dispatch RESERVES its estimated spend (settled or
		// cancelled below).
		res, berr := e.checkSpendBudget(e.runtimeOf(profile), nil, "", cost.Estimate(model, act.Prompt, ""))
		if berr != nil {
			e.shedForBudget(ctx, t, berr, shadow)
			return
		}
		spendRes = res
		if !e.acquire(ctx) {
			e.meter.Cancel(spendRes)
			return
		}
		e.recordAgentDispatch()
	}

	e.notif.Emit(ctx, notify.EventDispatch, t, act.Type)
	if act.Type == "command" {
		e.log("%s running (%s)", tag(t), actionDesc(act))
	}
	start := time.Now()
	ref, err := e.dispatchAgent(ctx, run, req)
	took := time.Since(start).Round(time.Second)
	if act.Type == "command" && err == nil && !ref.Skipped {
		tail := ""
		if tl := tailOutput(ref.Output); tl != "" {
			tail = "\n" + e.redact(tl)
		}
		e.log("%s command done (%s) in %s%s", tag(t), ref.Backend, took, tail)
	}
	e.auditDispatch(t, ref, err)
	// Cost accounting (#36 §14): charge the run's usage (runtime-reported
	// where the output carries it, else an approximate estimate) to the
	// budget scopes and the audit, settling the dispatch's reservation.
	// Output-less (background) runs meter the prompt side now; their output
	// lands in later accounting as approximate. Non-charging outcomes
	// (skip/queue/error) cancel the reservation instead.
	if act.Type == "agent" && err == nil && !ref.Skipped && !ref.Shadowed && !ref.Queued {
		e.recordUsage(t, identity, e.runtimeOf(profile), act.ID, "", "", spendRes, cost.FromRun(model, act.Prompt, ref.Output))
	} else {
		e.meter.Cancel(spendRes)
	}
	gated := act.Type == "agent" && !shadow

	// A catch-up whose PR already has a working agent did nothing — don't record it
	// (it isn't an attempt) and free the slot.
	if ref.Skipped {
		e.log("%s %s", tag(t), e.redact(ref.Output))
		if gated {
			e.release()
		}
		return
	}
	// A dispatch killed by our own shutdown (ctx cancelled / `paseo run` SIGTERM'd)
	// isn't a real attempt — don't count it toward backoff or escalate; the sweep
	// re-derives it cleanly on restart.
	if err != nil && interruptedByShutdown(ctx, err) {
		e.log("%s interrupted by shutdown — not counting an attempt", tag(t))
		if gated {
			e.release()
		}
		return
	}
	if !shadow {
		switch {
		case liveGate:
			// Never mark "done" on dispatch — the sweep re-derives completion. Just
			// count the attempt; backoff bounds retries of an unfixable state.
			_ = e.store.RecordAttempt(key, dkind, head)
		case err != nil:
			// A failed dispatch: count the try but don't consume the dedup signature,
			// so it retries next time instead of being suppressed forever.
			_ = e.store.RecordAttempt(key, dkind, head)
		default:
			_ = e.store.Record(key, dkind, t.Dedup, head)
		}
	}

	if err != nil {
		if tl := tailOutput(ref.Output); tl != "" {
			e.log("%s command output (tail):\n%s", tag(t), e.redact(tl))
		}
		e.notif.Emit(ctx, notify.EventEscalate, t, fmt.Sprintf("dispatch failed: %s", e.redact(err.Error())))
		if gated {
			e.release()
		}
		return
	}
	// A comment was handled (fresh agent, queued, or adopted) — raise the high-water
	// mark so the sweep's re-listing of recent comments won't re-dispatch this one.
	if id, _, ok := t.Cursor(); ok {
		_ = e.store.AdvanceCommentID(key, cursorMarkKey(t), id)
	}

	// A finished agent's captured output may carry the memory output contract.
	// Queued/adopted work has no final output here; shadow previews never write.
	// Single-action dispatches have no WorkflowRun record; the agent id is the
	// run identity that provenance (Source.Run) can trace back.
	if act.Type == "agent" && !shadow && !ref.Queued {
		e.harvestMemory(t, act.Agent, ref.AgentID, ref.Output, profile, nil)
	}

	if ref.Queued {
		// Work was handed to an agent already on the PR — no new agent, no slot to
		// hold; it'll drain the queue on its own.
		if ref.Adopted {
			e.log("%s adopted your open workspace agent %s", tag(t), ref.AgentID)
		} else {
			e.log("%s queued to agent %s", tag(t), ref.AgentID)
		}
		if gated {
			e.release()
		}
		return
	}
	e.notif.Emit(ctx, notify.EventComplete, t, ref.Backend)
	if gated && !ref.Shadowed && ref.AgentID != "" {
		go func() {
			defer e.recoverDispatch(ctx, t, store.WorkflowRun{}, "agent wait")
			defer e.release()
			run.WaitForAgent(ctx, ref.AgentID, agentWaitTimeout(profile))
		}()
	} else if gated {
		e.release()
	}
}

// newRun builds (and, unless shadow, persists) a WorkflowRun so a multi-step
// workflow can resume across a restart. The persisted trigger has its tokens
// stripped (they're re-minted on resume) and its Action detached (stored raw).
func (e *Engine) newRun(t core.Trigger, act config.Action, shadow bool) store.WorkflowRun {
	run := store.WorkflowRun{
		ID:       t.Kind + ":" + t.Key(),
		Source:   t.Source,
		Instance: t.Instance,
		Kind:     t.Kind,
		Repo:     t.Target.Repo,
		Number:   t.Target.Number,
		Outputs:  map[string]map[string]any{},
	}
	tp := t
	tp.Action = nil
	tp.Context = sanitizeContext(t)
	run.Trigger, _ = json.Marshal(tp)
	run.Action, _ = json.Marshal(act)
	if shadow || e.store == nil {
		run.ID = "" // shadow previews aren't tracked/persisted
		return run
	}
	_ = e.store.PutRun(run)
	return run
}

// saveRun persists an updated run (no-op for untracked/shadow runs).
func (e *Engine) saveRun(run store.WorkflowRun) {
	if run.ID != "" {
		_ = e.store.PutRun(run)
	}
}

// finishRun removes a completed/failed run from persistence.
func (e *Engine) finishRun(run store.WorkflowRun) {
	if run.ID != "" {
		_ = e.store.DeleteRun(run.ID)
	}
}

// recoverDispatch is the top-frame panic guard for a per-event dispatch
// goroutine. A panic inside runSteps/flow.Run/handoff.Review must not take the
// whole daemon down and every other in-flight run with it: recover here, log
// the stack, escalate to the operator, and clear the persisted run so it is
// recorded failed rather than left dangling as in-flight (which ResumeWorkflows
// would otherwise re-drive on the next start, straight back into the same
// panic). The goroutine's own deferred e.release() still runs — recover only
// swallows the panic, it does not skip the other defers — so the concurrency
// slot and any budget reservation are returned normally. run may be a zero
// value (no persisted run in scope, e.g. the WaitForAgent/review goroutines);
// finishRun is then a no-op.
func (e *Engine) recoverDispatch(ctx context.Context, t core.Trigger, run store.WorkflowRun, what string) {
	r := recover()
	if r == nil {
		return
	}
	e.log("%s PANIC in %s: %v\n%s", tag(t), what, r, debug.Stack())
	e.store.Audit(map[string]any{"event": "panic_recovered", "repo": t.Target.Repo,
		"number": t.Target.Number, "kind": t.Kind, "run": run.ID, "where": what})
	e.notif.Emit(ctx, notify.EventEscalate, t,
		fmt.Sprintf("internal error in %s — run recorded failed: %v", what, r))
	e.finishRun(run)
}

// sanitizeContext copies a trigger's context minus the facts its event
// declares secret (credentials are minted afresh on resume, never persisted).
func sanitizeContext(t core.Trigger) map[string]any {
	if t.Context == nil {
		return nil
	}
	secret := map[string]bool{}
	for _, k := range t.SecretFacts() {
		secret[k] = true
	}
	out := make(map[string]any, len(t.Context))
	for k, v := range t.Context {
		if secret[k] {
			continue
		}
		out[k] = v
	}
	return out
}

// LiveAgents lists the agent sessions the non-paseo runtimes have open (cli,
// acp, opencode, agent-deck) — `conductor status` asks for them over the
// control socket; paseo's own agents it reads from paseo.
func (e *Engine) LiveAgents() []controller.LiveAgent {
	if e.controllers == nil {
		return nil
	}
	return e.controllers.LiveAgents()
}

// interruptStaleHistory marks the history records a dead process left
// "running" as interrupted (store.InterruptStaleHistory): only records
// started before this engine was built, so a run this process already began
// is never touched.
func (e *Engine) interruptStaleHistory() {
	s, ok := e.store.(interface {
		InterruptStaleHistory(before time.Time) []string
	})
	if !ok {
		return
	}
	for _, id := range s.InterruptStaleHistory(e.started) {
		e.log("engine: history run %s was left running by a stopped daemon — recorded interrupted", id)
		e.store.Audit(map[string]any{"event": "history_interrupted", "run": id})
	}
}

// ResumeWorkflows re-runs any workflow that was in-flight when the conductor last
// stopped. Prior steps' outputs are restored; the interrupted step re-runs
// (at-least-once). Declared credentials are minted afresh (they were never
// persisted).
func (e *Engine) ResumeWorkflows(ctx context.Context) {
	e.interruptStaleHistory()
	// Runs that were waiting re-queue after every run that was in flight has
	// resumed, so a run holding a serialization key gets it back first.
	type requeue struct {
		r   store.WorkflowRun
		t   core.Trigger
		act config.Action
	}
	var waiting []requeue
	defer func() {
		for _, q := range waiting {
			e.requeueFlowRun(ctx, q.r, q.t, q.act)
		}
	}()
	for _, r := range e.store.PendingRuns() {
		var t core.Trigger
		var act config.Action
		if json.Unmarshal(r.Trigger, &t) != nil || json.Unmarshal(r.Action, &act) != nil {
			e.log("engine: resume %s: unreadable, dropping", r.ID)
			_ = e.store.DeleteRun(r.ID)
			continue
		}
		// A flow run resumes through the flow runner (its own checkpoint
		// model); token re-minting below still applies first when possible.
		if act.FlowRef != "" {
			if e.flow == nil {
				e.log("engine: resume %s: flow run but no flow runner — leaving for next start", r.ID)
				continue
			}
			if strings.HasPrefix(r.ID, queuedRunPrefix) {
				if !r.TargetClosedAt.IsZero() {
					// Its target closed while it waited, and the daemon
					// stopped before it was dropped.
					e.log("%s not re-queued — its target closed while it waited", tag(t))
					_ = e.store.DeleteRun(r.ID)
					continue
				}
				waiting = append(waiting, requeue{r, t, act})
				continue
			}
			e.resumeFlowRun(ctx, r, t, act)
			continue
		}
		t.Action = act
		// Credentials are minted afresh for the resumed run (the recorded
		// ones were never persisted). One that cannot be minted yet (its
		// plugin is still starting) schedules a bounded per-run recheck
		// (recheckResumeRun/scheduleResumeRecheck, finding 2) rather than
		// leaving the run pending with nothing revisiting it until the next
		// daemon restart — ctx-aware, and never blocking this sequential
		// loop over every OTHER pending run.
		e.recheckResumeRun(ctx, r, t, act)
	}
}

// Backoff schedule for retries past max_attempts_per_head: 10m, 30m, 90m, … ×3
// each step, capped at 24h. Never a permanent give-up — a struggling PR just
// retries with widening gaps (longer elapsed ⇒ less likely recoverable).
const (
	retryBackoffBase   = 10 * time.Minute
	retryBackoffFactor = 3
	// retryBackoffMax caps the gap between retries of a struggling (pr,kind,head).
	// Kept to an hour so a stuck item is re-attempted promptly once whatever
	// blocked it clears — a day-long ceiling meant a fixable state could sit
	// unretried for ~24h. Per-connector overridable via policy.backoff.max.
	retryBackoffMax = 1 * time.Hour
	// defaultMaxAttempts is the soft threshold (retries before backoff begins) when
	// an action doesn't set max_attempts_per_head. new_comment is exempt — distinct
	// comments share a kind@head attempt key, so a cap there would throttle real work.
	defaultMaxAttempts = 3
	// parkAttemptMultiple sets the PARK ceiling as a multiple of the soft threshold:
	// a struggling (pr,kind,head) gets ~soft quick tries, then backoff-retries up to
	// this multiple, then is PARKED (stop entirely; resumes on new commits). Bounds
	// the hourly-forever retry a stuck fixer would otherwise sit in.
	parkAttemptMultiple = 2
)

// parkAfter is the attempt count at which a (pr,kind,head) is parked.
func parkAfter(soft int) int { return soft * parkAttemptMultiple }

// tag is a stable log prefix tying a line to its integration + target + kind, so
// all work for one PR/issue is greppable: engine[<instance> <repo>#<num> <kind>#<variant>].
func tag(t core.Trigger) string {
	id := t.Target.Repo
	if t.Target.PR > 0 {
		id = fmt.Sprintf("%s#%d", id, t.Target.PR)
	} else if t.Target.Issue > 0 {
		id = fmt.Sprintf("%s#%d", id, t.Target.Issue)
	}
	return fmt.Sprintf("engine[%s %s %s]", t.Instance, id, t.Kind+variantSuffix(t.Variant))
}

// variantSuffix renders "#name" for logs when a trigger is a named variant.
func variantSuffix(v string) string {
	if v == "" {
		return ""
	}
	return "#" + v
}

// interruptedByShutdown reports whether a dispatch error is just the daemon going
// down (ctx cancelled, or the `paseo run` child killed by our SIGTERM) rather than
// a real failure — so we don't burn an attempt or escalate on a clean shutdown.
func interruptedByShutdown(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "signal: terminated") ||
		strings.Contains(s, "signal: killed") ||
		strings.Contains(s, "context canceled")
}

// runnerFor resolves the controller that runs an agent (from the profile's
// `controller:`, then the default:true controller, then the built-in paseo) and
// returns its dispatch surface. An error means the controller is unknown or its
// transport isn't runnable in this build — the caller escalates rather than
// silently dispatching through the wrong runtime. For today's configs (no
// `controllers:` block) this always resolves to the paseo dispatcher.
func (e *Engine) runnerFor(profile config.Step) (Dispatcher, error) {
	// RuntimeName() honors the connectors-model `runtime:` field (falling back
	// to the legacy `controller:`). Reading `.Controller` directly here left a
	// `runtime:`-only profile resolving to the default runtime on first
	// dispatch, even though the session-affinity path already used
	// RuntimeName() — so a plugin/ACP runtime selected via `runtime:` was
	// silently skipped until a follow-up turn (#54).
	run, err := e.controllers.RunnerFor(profile.Runtime)
	if err != nil {
		return nil, err
	}
	return run, nil
}

// actionProfile resolves a legacy Action's `agent:` to the step it points at
// and that step's identity. Deny-by-default: a reference that names nothing
// yields an empty step, so an Action can never inherit memory access or a
// skill grant the operator did not write down somewhere addressable — and
// the raw string stays the identity, so nothing about its history moves.
//
// When the reference DOES resolve, the identity is the referenced step's,
// which is what the session sweep computes when it walks the config looking
// for an `end_on:` to honor. Two different answers there would bind a
// session under one key and try to evict it under another.
func (e *Engine) actionProfile(ref string) (config.Step, string) {
	if e.cfg == nil || ref == "" {
		return config.Step{}, ref
	}
	s, identity, err := e.cfg.FindStepIdentity(ref)
	if err != nil {
		return config.Step{}, ref
	}
	return *s, identity
}

// controllerFor resolves the controller (not just its runner) that owns an
// agent's sessions — the review hand-off needs it to open/resume a broker session
// (NewSession/ResumeSession), not only the dispatch runner.
func (e *Engine) controllerFor(profile config.Step) (controller.Controller, error) {
	return e.controllers.Resolve(profile.Runtime)
}

// acquire takes a concurrency slot at normal priority, blocking until one is
// free (backpressure). Returns false if the context is cancelled first. No-op
// (true) when uncapped.
func (e *Engine) acquire(ctx context.Context) bool {
	return e.acquireFor(ctx, false)
}

// acquireFor is acquire at a trigger's slot priority (slotPriority).
func (e *Engine) acquireFor(ctx context.Context, interactive bool) bool {
	return e.acquireWatch(ctx, interactive, nil)
}

// acquireWatch is acquireFor, telling pos (when set) how many runs are ahead
// of this one while it waits (slots.acquireWatch).
func (e *Engine) acquireWatch(ctx context.Context, interactive bool, pos func(ahead int)) bool {
	if e.sem == nil {
		return true
	}
	return e.sem.acquireWatch(ctx, slotPriority(interactive), pos)
}

// release returns a concurrency slot.
func (e *Engine) release() {
	if e.sem != nil {
		e.sem.release()
	}
}

// redact scrubs tracked secret values ("" resolver = passthrough).
func (e *Engine) redact(v string) string {
	if e.secrets == nil {
		return v
	}
	return e.secrets.Redact(v)
}

// redactArgv scrubs an argv copy for audit.
func (e *Engine) redactArgv(argv []string) []string {
	if e.secrets == nil || len(argv) == 0 {
		return argv
	}
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = e.secrets.Redact(a)
	}
	return out
}

// auditDispatch writes the dispatch audit entry and logs the outcome.
func (e *Engine) auditDispatch(t core.Trigger, ref dispatch.RunRef, err error) {
	outcome := "ok"
	switch {
	case err != nil:
		outcome = "failed"
	case ref.Skipped:
		outcome = "skipped"
	case ref.Adopted:
		outcome = "adopted"
	case ref.Queued:
		outcome = "queued"
	case ref.Shadowed:
		outcome = "shadow"
	}
	entry := map[string]any{
		"event": "dispatch", "repo": t.Target.Repo, "number": t.Target.Number,
		"kind": t.Kind, "backend": ref.Backend, "argv": e.redactArgv(ref.Argv),
		"shadow": ref.Shadowed, "agent_id": ref.AgentID, "outcome": outcome,
	}
	if err != nil {
		entry["error"] = e.redact(err.Error())
		e.log("%s dispatch failed: %s", tag(t), e.redact(err.Error()))
	} else {
		e.log("%s dispatched (backend=%s shadow=%v)", tag(t), ref.Backend, ref.Shadowed)
	}
	e.store.Audit(entry)
}

// agentWaitTimeout bounds how long a slot is held waiting for an agent to idle,
// so a stuck agent eventually frees its slot. Derived from the profile's
// wait_timeout (plus grace), else a one-hour backstop.
func agentWaitTimeout(p config.Step) time.Duration {
	if d := p.WaitTimeout.D(); d > 0 {
		return d + 5*time.Minute
	}
	return time.Hour
}

// remediate runs one step of a declared remediation. handled=true means the
// trigger is done for now: the run is still in flight (its completion
// re-triggers), the declared triage says its failure is not one to act on,
// or the remedy was requested (a fresh failure re-triggers). false falls
// through to dispatching the fixer.
func (e *Engine) remediate(ctx context.Context, t core.Trigger, rem *sdk.RemediateSemantics, act config.Action, key, head string, run any) bool {
	// A run id arrives as a JSON number (float64): print it as the integer
	// it is, not 4.166e+10.
	runID := toInt64(run)
	waitKey := fmt.Sprintf("%s|%d", key, runID)
	// This call runs synchronously in process(), fed by Run's single
	// dispatch loop: unlike most invoke call sites it deliberately does NOT
	// go through connector.RetryContract (which sleeps). On rate_limited/
	// not_ready it defers a re-emit of t instead (deferAndReemit) so one
	// slow remediation status check cannot stall every other queued
	// trigger; only once that is exhausted (or the error is some other
	// code) does it fall through to today's handling.
	out, err := e.invokeVerb(ctx, t.Instance, rem.Status.Verb, core.DeclaredArgs(rem.Status.Args, t.Facts()))
	if ce, ok := connector.AsContractError(err); ok && ce.IsTargetGone() {
		// Honored as a stop ONLY when it names THIS run's own target
		// (finding 11): the status verb addresses the run's own target by
		// construction (rem.Status.Args is templated from t.Facts()), but a
		// generic check still guards against a plugin naming the wrong one.
		if ce.TargetGoneMatchesKey(t.DeclaredKey()) {
			// The target this remediation (and the fixer it would otherwise
			// dispatch) acts on is gone: stop — handled, not a failure, and no
			// fixer dispatch for a target that no longer exists.
			e.log("%s remediation %s: target gone — dropping", tag(t), rem.Status.Verb)
			e.runWait.Delete(waitKey)
			return true
		}
		e.log("%s remediation %s: target_gone for a different target than this run's own — not stopping", tag(t), rem.Status.Verb)
	}
	if e.deferAndReemit(ctx, t, "remediation status "+rem.Status.Verb, err) {
		return true // handled for now: re-emit scheduled, no fixer dispatch yet
	}
	// Past the deferral point (success, or a non-deferrable/exhausted
	// error): a later, unrelated rate_limited/not_ready answer for this
	// status verb gets its own full re-emit budget.
	e.clearDeferredFor(t, "remediation status "+rem.Status.Verb)
	// A failed status read leaves nothing to triage: the run is remedied as
	// an ordinary failure, as before.
	verdict := sdk.RemediationRemedy
	if err == nil {
		var terr error
		verdict, terr = t.Semantics().RemediateVerdict(out)
		if terr != nil {
			e.log("%s remediation triage for run %d: %v", tag(t), runID, terr)
		}
	}
	if verdict == sdk.RemediationWait {
		// Every sibling event of a still-running run lands here; say it
		// once per run and state, not once per event.
		state := fmt.Sprint(out["status"])
		if prev, _ := e.runWait.Swap(waitKey, state); prev != state {
			e.log("%s run %d still %s — waiting for it to finish", tag(t), runID, state)
		}
		return true
	}
	e.runWait.Delete(waitKey)
	switch verdict {
	case sdk.RemediationSkip:
		// Superseded or stopped on purpose: nothing to remedy and nothing
		// for a fixer to fix. No budget is spent.
		e.store.Audit(map[string]any{"event": "remediation", "outcome": "skipped", "repo": t.Target.Repo,
			"number": t.Target.Number, "run": runID})
		e.log("%s run %d: not a failure to act on (remediate_triage.skip_when) — no remedy, no fixer", tag(t), runID)
		return true
	case sdk.RemediationInfra:
		budget := t.Semantics().RemediateTriage.Infra.Budget
		if budget <= 0 {
			budget = 1
		}
		ikey := t.Kind + "_infra_rerun"
		if e.store.Attempts(key, ikey, head) < budget {
			return e.requestRemedy(ctx, t, rem, key, head, runID, ikey, "infra")
		}
		e.log("%s run %d: infrastructure failure past its retry budget (%d) — treating it as an ordinary failure", tag(t), runID, budget)
	}
	budget := act.FlakyRerun.Max
	if budget <= 0 {
		budget = rem.Budget
	}
	if budget <= 0 {
		budget = 1
	}
	rkey := t.Kind + "_rerun"
	if e.store.Attempts(key, rkey, head) >= budget {
		return false
	}
	return e.requestRemedy(ctx, t, rem, key, head, runID, rkey, "")
}

// requestRemedy invokes the declared remedy for runID and, once it is
// requested, counts it against budget key rkey at this revision. reason
// ("" or "infra") rides the audit record and the log line.
func (e *Engine) requestRemedy(ctx context.Context, t core.Trigger, rem *sdk.RemediateSemantics, key, head string, runID int64, rkey, reason string) bool {
	if _, err := e.invokeVerb(ctx, t.Instance, rem.Action.Verb, core.DeclaredArgs(rem.Action.Args, t.Facts())); err != nil {
		if ce, ok := connector.AsContractError(err); ok && ce.IsTargetGone() {
			// Honored as a stop ONLY when it names THIS run's own target
			// (finding 11) — see the matching comment on the status verb in
			// remediate.
			if ce.TargetGoneMatchesKey(t.DeclaredKey()) {
				e.log("%s remediation %s: target gone — dropping (no fixer dispatch)", tag(t), rem.Action.Verb)
				return true
			}
			e.log("%s remediation %s: target_gone for a different target than this run's own — not stopping", tag(t), rem.Action.Verb)
		}
		if e.deferAndReemit(ctx, t, "remediation action "+rem.Action.Verb, err) {
			return true // handled for now: re-emit scheduled, no fixer dispatch yet
		}
		e.clearDeferredFor(t, "remediation action "+rem.Action.Verb)
		// Not requested, so the attempt is not counted; dispatch the fixer.
		e.log("%s remediation %s for run %d: %v — dispatching the fixer instead", tag(t), rem.Action.Verb, runID, err)
		return false
	}
	e.clearDeferredFor(t, "remediation action "+rem.Action.Verb)
	_ = e.store.Record(key, rkey, head, head)
	rec := map[string]any{"event": "remediation", "verb": rem.Action.Verb, "repo": t.Target.Repo,
		"number": t.Target.Number, "run": runID}
	if reason != "" {
		rec["reason"] = reason
	}
	e.store.Audit(rec)
	if reason != "" {
		e.log("%s remediation %s requested (run %d, %s)", tag(t), rem.Action.Verb, runID, reason)
	} else {
		e.log("%s remediation %s requested (run %d)", tag(t), rem.Action.Verb, runID)
	}
	return true
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

// cursorMarkKey is the high-water-mark key for a trigger's declared cursor:
// its stream, suffixed per variant for connectors-model triggers so sibling
// triggers on the same event keep independent marks.
func cursorMarkKey(t core.Trigger) string {
	_, stream, _ := t.Cursor()
	if act, ok := t.Action.(config.Action); ok && act.FlowRef != "" && t.Variant != "" {
		stream += "#" + t.Variant
	}
	return stream
}

func shadowNote(shadow bool) string {
	if shadow {
		return ", shadow"
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
