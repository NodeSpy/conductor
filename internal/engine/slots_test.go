package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/NodeSpy/conductor/internal/config"
	"github.com/NodeSpy/conductor/internal/connector"
	"github.com/NodeSpy/conductor/internal/core"
	"github.com/NodeSpy/conductor/internal/flow"
	"github.com/NodeSpy/conductor/internal/secrets"
	"github.com/NodeSpy/conductor/internal/store"
)

// acquireAsync starts an acquire and reports its result on the returned channel.
func acquireAsync(s *slots, prio int) <-chan bool {
	ch := make(chan bool, 1)
	go func() { ch <- s.acquire(context.Background(), prio) }()
	return ch
}

// waitQueued blocks until n acquires are parked in the pool.
func waitQueued(t *testing.T, s *slots, n int) {
	t.Helper()
	waitCond(t, "queued waiters", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.queued() == n
	})
}

func TestSlotsHighPriorityJumpsTheQueue(t *testing.T) {
	s := newSlots(1)
	if !s.acquire(context.Background(), prioNormal) {
		t.Fatal("first acquire failed")
	}
	normal := acquireAsync(s, prioNormal)
	waitQueued(t, s, 1)
	high := acquireAsync(s, prioHigh)
	waitQueued(t, s, 2)

	s.release() // the freed slot goes to the high-priority waiter, not the older normal one
	select {
	case <-high:
	case <-time.After(time.Second):
		t.Fatal("high-priority waiter was not served first")
	}
	select {
	case <-normal:
		t.Fatal("normal waiter got a slot while the cap was full")
	case <-time.After(30 * time.Millisecond):
	}
	s.release()
	select {
	case <-normal:
	case <-time.After(time.Second):
		t.Fatal("normal waiter never served")
	}
}

func TestSlotsFIFOWithinAPriority(t *testing.T) {
	s := newSlots(1)
	s.acquire(context.Background(), prioNormal)
	first := acquireAsync(s, prioNormal)
	waitQueued(t, s, 1)
	second := acquireAsync(s, prioNormal)
	waitQueued(t, s, 2)
	s.release()
	select {
	case <-first:
	case <-second:
		t.Fatal("later waiter served before the earlier one")
	case <-time.After(time.Second):
		t.Fatal("no waiter served")
	}
}

func TestSlotsCancelledWaiterDoesNotLeakTheSlot(t *testing.T) {
	s := newSlots(1)
	s.acquire(context.Background(), prioNormal)
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan bool, 1)
	go func() { res <- s.acquire(ctx, prioNormal) }()
	waitQueued(t, s, 1)
	cancel()
	if <-res {
		t.Fatal("cancelled acquire reported success")
	}
	s.release()
	// The only slot is free again: a fresh acquire succeeds without waiting.
	done := acquireAsync(s, prioNormal)
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("acquire failed")
		}
	case <-time.After(time.Second):
		t.Fatal("slot leaked by the cancelled waiter")
	}
	if s.full() != true {
		t.Fatal("cap 1 with one holder should be full")
	}
}

// With every slot held, processing a flow trigger must return at once — the
// wait belongs to the run's goroutine, not the engine loop — and the run starts
// as soon as a slot frees.
func TestFlowWaitForSlotDoesNotBlockTheLoop(t *testing.T) {
	cfg := "policy: { concurrency: { max_agents: 1 } }\n" + gateCfg
	eng, _, _, _ := buildFlowEngine(t, cfg)
	if !eng.acquire(context.Background()) { // a long fixer holds the only slot
		t.Fatal("acquire")
	}
	before := gateCalls()
	returned := make(chan struct{})
	go func() {
		eng.process(context.Background(), flowTrigger("s1"))
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("process blocked the engine loop waiting for a slot")
	}
	time.Sleep(30 * time.Millisecond)
	if gateCalls() != before {
		t.Fatal("flow ran while the cap was full")
	}
	eng.release()
	waitCond(t, "flow run after the slot freed", func() bool { return gateCalls() > before })
}

// The same event delivered again while its run waits for a slot folds into
// it: one run, carrying the newest delivery.
func TestFlowWaitingRunCoalescesNewestEvent(t *testing.T) {
	cfg := "policy: { concurrency: { max_agents: 1 } }\n" + gateCfg
	eng, _, _, _ := buildFlowEngine(t, cfg)
	eng.acquire(context.Background())
	gateConnMu.Lock()
	gateConnCalls = nil
	gateConnMu.Unlock()

	older := flowTrigger("c1")
	older.Context = map[string]any{"msg": "older"}
	newer := flowTrigger("c1")
	newer.Force = true // a redelivery the dedup gate lets through
	newer.Context = map[string]any{"msg": "newer"}
	eng.process(context.Background(), older)
	eng.process(context.Background(), newer)
	eng.release()

	waitCond(t, "coalesced run", func() bool { return gateCalls() == 1 })
	time.Sleep(50 * time.Millisecond)
	gateConnMu.Lock()
	defer gateConnMu.Unlock()
	if len(gateConnCalls) != 1 {
		t.Fatalf("runs: %d, want 1 (the waiting duplicate should coalesce)", len(gateConnCalls))
	}
	if got, _ := gateConnCalls[0]["text"].(string); !strings.Contains(got, "newer") {
		t.Fatalf("ran with %q, want the newest event", got)
	}
}

// Other events for a flow+target whose run is waiting for a slot are not that
// run's event over again: each gets its own run, in the order they arrived,
// and a redelivery of one of them adds none.
func TestFlowWaitingRunKeepsOtherEvents(t *testing.T) {
	cfg := "policy: { concurrency: { max_agents: 1 } }\n" + gateCfg
	eng, _, _, _ := buildFlowEngine(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The engine loop's part: an event the engine emits is processed. Only
	// after the slot frees does one arrive, so it never overlaps the
	// process calls below.
	go func() {
		for {
			select {
			case tr := <-eng.ch:
				eng.process(ctx, tr)
			case <-ctx.Done():
				return
			}
		}
	}()
	eng.acquire(context.Background())
	gateConnMu.Lock()
	gateConnCalls = nil
	gateConnMu.Unlock()

	for _, ev := range []struct{ dedup, msg string }{{"c1", "first"}, {"c2", "second"}, {"c3", "third"}, {"c2", "second"}} {
		tr := flowTrigger(ev.dedup)
		tr.Context = map[string]any{"msg": ev.msg}
		eng.process(context.Background(), tr)
	}
	eng.release()

	waitCond(t, "a run per event", func() bool { return gateCalls() == 3 })
	time.Sleep(50 * time.Millisecond)
	gateConnMu.Lock()
	defer gateConnMu.Unlock()
	var got []string
	for _, c := range gateConnCalls {
		text, _ := c["text"].(string)
		got = append(got, text)
	}
	if len(got) != 3 || !strings.Contains(got[0], "first") || !strings.Contains(got[1], "second") || !strings.Contains(got[2], "third") {
		t.Fatalf("runs %q, want first, second, third", got)
	}
}

// A fixer that was waiting for a slot when its PR merged must not run: there
// is no branch left to push to (it would re-create the deleted branch, or open
// a follow-up PR nobody asked for). A trigger queued after the close — a
// reopened PR — still runs.
func TestFlowWaitingFixerDroppedWhenPRCloses(t *testing.T) {
	cfg := "policy: { concurrency: { max_agents: 1 } }\n" + gateCfg
	eng, _, _, _ := buildFlowEngine(t, cfg)
	eng.acquire(context.Background())
	before := gateCalls()

	fix := flowTrigger("fix1")
	fix.Kind = "new_comment"
	eng.process(context.Background(), fix)
	closed := flowTrigger("")
	closed.Kind = "_closed"
	closed.Action = nil // an unrouted closing event carries no trigger's work
	eng.process(context.Background(), closed)
	eng.release()

	time.Sleep(100 * time.Millisecond)
	if gateCalls() != before {
		t.Fatal("a fixer queued before the PR closed still ran")
	}

	// Queued after the close (the PR was reopened): runs normally.
	again := flowTrigger("fix2")
	again.Kind = "new_comment"
	eng.process(context.Background(), again)
	waitCond(t, "fixer queued after the close", func() bool { return gateCalls() > before })
}

// stopRecDispatcher is a runtime that records StopTarget calls.
type stopRecDispatcher struct {
	fakeFlowDispatcher
	mu      sync.Mutex
	stopped []string
}

func (d *stopRecDispatcher) StopTarget(_ context.Context, key string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, key)
	return 1
}

// When a PR's _closed arrives, the engine asks every runtime to stop the
// fixers still running on it.
func TestClosedPRStopsRunningFixers(t *testing.T) {
	registerGateConn()
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(gateCfg), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.NormalizeTriggers(); err != nil {
		t.Fatal(err)
	}
	reg, err := connector.Build(&cfg, connector.Deps{Secrets: secrets.New(), Config: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	st := newFlowGateStore()
	d := &stopRecDispatcher{}
	eng := New(Options{Config: &cfg, Store: st, Dispatch: d, Notifier: &fakeNotif{},
		Flow: flow.New(flow.Runner{Cfg: &cfg, Conns: reg, Secrets: secrets.New(), Store: st}), Connectors: reg})

	closed := flowTrigger("")
	closed.Kind = "_closed"
	closed.Action = nil // an unrouted closing event carries no trigger's work
	eng.process(context.Background(), closed)

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.stopped) != 1 || d.stopped[0] != closed.Key() {
		t.Fatalf("StopTarget calls = %v, want one for %s", d.stopped, closed.Key())
	}
}

// A run bound to its target that was in flight when the target closed, and
// that the daemon stopped before it ended, is not carried on after the
// restart: the close was recorded on the stored run, and the resumed run
// starts stopped. A run on a target that did not close resumes.
func TestRunWhoseTargetClosedIsNotResumedAfterARestart(t *testing.T) {
	registerGateConn()
	build := func(st *store.Store) *Engine {
		t.Helper()
		var cfg config.Config
		if err := yaml.Unmarshal([]byte(gateCfg), &cfg); err != nil {
			t.Fatal(err)
		}
		if err := cfg.NormalizeTriggers(); err != nil {
			t.Fatal(err)
		}
		reg, err := connector.Build(&cfg, connector.Deps{Secrets: secrets.New(), Config: &cfg})
		if err != nil {
			t.Fatal(err)
		}
		notif := &fakeNotif{}
		runner := flow.New(flow.Runner{Cfg: &cfg, Conns: reg, Secrets: secrets.New(), Store: st, Notif: notif})
		return New(Options{Config: &cfg, Store: st, Dispatch: fakeFlowDispatcher{}, Notifier: notif, Flow: runner, Connectors: reg})
	}
	st := tempStore(t)
	fix := flowTrigger("fix1")
	fix.Kind = "new_comment"
	fix.Context = map[string]any{"msg": "closed target"}
	open := fix
	open.Target.Number = 2
	open.Context = map[string]any{"msg": "open target"}
	for _, tr := range []core.Trigger{fix, open} {
		if err := st.PutRun(flowRunRecord(tr)); err != nil { // in flight in the last daemon life
			t.Fatal(err)
		}
	}

	// The last daemon life: the close arrives, and the daemon stops before
	// the run on that target reaches its next step.
	closed := flowTrigger("")
	closed.Kind = "_closed"
	closed.Action = nil
	build(st).process(context.Background(), closed)
	var marked int
	for _, r := range st.PendingRuns() {
		if !r.TargetClosedAt.IsZero() {
			marked++
		}
	}
	if marked != 1 {
		t.Fatalf("%d stored runs marked closed, want the one on the closed target", marked)
	}

	// The restart.
	posted := func(msg string) int {
		gateConnMu.Lock()
		defer gateConnMu.Unlock()
		n := 0
		for _, c := range gateConnCalls {
			if s, _ := c["text"].(string); s == msg {
				n++
			}
		}
		return n
	}
	build(st).ResumeWorkflows(context.Background())
	waitCond(t, "the run on the open target to resume", func() bool { return posted("open target") == 1 })
	waitCond(t, "both runs to end", func() bool { return len(st.PendingRuns()) == 0 })
	if n := posted("closed target"); n != 0 {
		t.Fatalf("a run whose target closed ran %d step(s) after the restart", n)
	}
}
