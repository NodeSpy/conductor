package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NodeSpy/conductor/internal/core"
	"github.com/NodeSpy/conductor/internal/store"
	sdk "github.com/NodeSpy/conductor/pkg/plugin"
)

// queueMarkStore keeps the comment high-water mark like the real store, and
// notes every raise that went past a comment no queued record or started run
// still holds: a restart could never bring such a comment back.
type queueMarkStore struct {
	*runRecStore
	mmu    sync.Mutex
	marks  map[string]int64
	unsafe []int64
}

func newQueueMarkStore() *queueMarkStore {
	return &queueMarkStore{
		runRecStore: &runRecStore{flowGateStore: newFlowGateStore(), recs: map[string]store.WorkflowRun{}},
		marks:       map[string]int64{},
	}
}

func (s *queueMarkStore) LastCommentID(key, kind string) int64 {
	s.mmu.Lock()
	defer s.mmu.Unlock()
	return s.marks[key+"|"+kind]
}

func (s *queueMarkStore) AdvanceCommentID(key, kind string, id int64) error {
	// Every queued comment must be held by its own record when the mark
	// moves to id: one the mark passes that lives only in memory is lost.
	held := map[int64]bool{}
	for _, r := range s.PendingRuns() {
		if strings.HasPrefix(r.ID, queuedRunPrefix) {
			held[cursorIDOf(r.Trigger)] = true
		}
	}
	s.mmu.Lock()
	defer s.mmu.Unlock()
	if !held[id] {
		s.unsafe = append(s.unsafe, id)
	}
	if id > s.marks[key+"|"+kind] {
		s.marks[key+"|"+kind] = id
	}
	return nil
}

// cursorIDOf is the cursor id of a persisted trigger.
func cursorIDOf(raw json.RawMessage) int64 {
	var tr core.Trigger
	if json.Unmarshal(raw, &tr) != nil {
		return 0
	}
	id, _, _ := tr.Cursor()
	return id
}

// queuedComment is a discrete event with a cursor (as a review comment
// declares one) and no dedup signature of its own.
func queuedComment(id int64, msg string) core.Trigger {
	tr := flowTrigger("")
	tr.Context = map[string]any{"msg": msg, "comment_id": id}
	tr.Sem = &sdk.EventSemantics{Cursor: &sdk.CursorSemantics{ID: "comment_id"}}
	return tr
}

// queuedLevel is a level-triggered condition (only its latest state matters).
func queuedLevel(msg string) core.Trigger {
	tr := flowTrigger("")
	tr.Context = map[string]any{"msg": msg}
	tr.Sem = &sdk.EventSemantics{Completion: &sdk.Completion{Level: &sdk.LevelCompletion{}}}
	return tr
}

// The regression: a run holds the target (max_runs 1); three distinct
// comments arrive in a burst. Each gets its own run, in arrival order — none
// is folded into another — and the high-water mark never passes a comment
// that only memory holds.
func TestQueuedDistinctCommentsEachRunInOrder(t *testing.T) {
	st := newQueueMarkStore()
	log := &logBuf{}
	eng := capEngine(t, runCapCfg, st.runRecStore, log)
	eng.store = st
	held := holdTriggerSlot(t, eng)
	resetGateCalls()

	for i, msg := range []string{"first", "second", "third"} {
		eng.process(context.Background(), queuedComment(int64(100+i), msg))
	}
	if q := st.queued(); len(q) != 3 {
		t.Fatalf("queued records = %v, want one per comment", q)
	}
	if log.has("coalesced") {
		t.Fatal("a distinct comment was coalesced into another")
	}
	held.release()

	got := gateTexts(waitGateCalls(t, 3))
	if strings.Join(got, ",") != "first,second,third" {
		t.Fatalf("runs %q, want first, second, third", got)
	}
	waitCond(t, "queued records removed", func() bool { return len(st.queued()) == 0 })
	st.mmu.Lock()
	defer st.mmu.Unlock()
	if len(st.unsafe) > 0 {
		t.Fatalf("the comment mark moved to %v while that comment was held only in memory", st.unsafe)
	}
}

// The same comment delivered again (an edit keeps its id) is that comment's
// run over again: it folds into it, newest delivery kept.
func TestQueuedSameCommentRedeliveredCoalesces(t *testing.T) {
	st := &runRecStore{flowGateStore: newFlowGateStore(), recs: map[string]store.WorkflowRun{}}
	log := &logBuf{}
	eng := capEngine(t, runCapCfg, st, log)
	held := holdTriggerSlot(t, eng)
	resetGateCalls()

	eng.process(context.Background(), queuedComment(7, "before edit"))
	eng.process(context.Background(), queuedComment(8, "other"))
	edited := queuedComment(7, "after edit")
	edited.Force = true // a redelivery the dedup gate lets through
	eng.process(context.Background(), edited)
	if !log.has("coalesced") {
		t.Fatal("the redelivery was not coalesced")
	}
	if q := st.queued(); len(q) != 2 {
		t.Fatalf("queued records = %v, want two (one per comment)", q)
	}
	held.release()
	got := gateTexts(waitGateCalls(t, 2))
	time.Sleep(50 * time.Millisecond)
	if n := gateCalls(); n != 2 {
		t.Fatalf("runs = %d, want 2", n)
	}
	if strings.Join(got, ",") != "after edit,other" {
		t.Fatalf("runs %q, want the newest delivery in the first comment's place, then the other", got)
	}
}

// Level-triggered events are the latest state of one condition: they
// coalesce to the newest. A level event never replaces a queued discrete one.
func TestQueuedLevelEventsCoalesceButNeverReplaceAComment(t *testing.T) {
	st := &runRecStore{flowGateStore: newFlowGateStore(), recs: map[string]store.WorkflowRun{}}
	log := &logBuf{}
	eng := capEngine(t, runCapCfg, st, log)
	held := holdTriggerSlot(t, eng)
	resetGateCalls()

	eng.process(context.Background(), queuedComment(5, "comment"))
	eng.process(context.Background(), queuedLevel("state 1"))
	eng.process(context.Background(), queuedLevel("state 2"))
	held.release()
	got := gateTexts(waitGateCalls(t, 2))
	time.Sleep(50 * time.Millisecond)
	if n := gateCalls(); n != 2 {
		t.Fatalf("runs = %d (%q), want 2", n, got)
	}
	if strings.Join(got, ",") != "comment,state 2" {
		t.Fatalf("runs %q, want the comment, then the newest state", got)
	}
}

// Past the bound an event is dropped, and the drop is logged.
func TestQueuedOverflowIsLogged(t *testing.T) {
	st := &runRecStore{flowGateStore: newFlowGateStore(), recs: map[string]store.WorkflowRun{}}
	log := &logBuf{}
	eng := capEngine(t, runCapCfg, st, log)
	holdTriggerSlot(t, eng)
	// Never released: the queued runs end with ctx, not by running (they
	// would run into the next test's).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range maxQueuedPerTarget + 1 {
		eng.process(ctx, queuedComment(int64(1000+i), fmt.Sprint("c", i)))
	}
	if q := st.queued(); len(q) != maxQueuedPerTarget {
		t.Fatalf("queued records = %d, want %d", len(q), maxQueuedPerTarget)
	}
	if !log.has(fmt.Sprintf("dropped — %d runs already queued", maxQueuedPerTarget)) {
		t.Fatal("the overflow drop was not logged")
	}
}

// Every queued comment survives a restart, and they run in the order they
// arrived. A dozen, so a re-queue that follows the store's (map) order
// rather than arrival order shows.
func TestQueuedCommentsSurviveARestartInOrder(t *testing.T) {
	st := &runRecStore{flowGateStore: newFlowGateStore(), recs: map[string]store.WorkflowRun{}}
	log := &logBuf{}
	eng := capEngine(t, runCapCfg, st, log)
	holdTriggerSlot(t, eng)
	ctx, stop := context.WithCancel(context.Background())
	var want []string
	for i := range 12 {
		msg := fmt.Sprint("c", i)
		want = append(want, msg)
		eng.process(ctx, queuedComment(int64(200+i), msg))
		time.Sleep(2 * time.Millisecond) // distinct queue times, as real arrivals have
	}
	stop() // the daemon goes down with all of them queued
	time.Sleep(30 * time.Millisecond)
	if q := st.queued(); len(q) != len(want) {
		t.Fatalf("queued records after shutdown = %d, want all %d kept", len(q), len(want))
	}

	resetGateCalls()
	eng2 := capEngine(t, runCapCfg, st, log)
	eng2.ResumeWorkflows(context.Background())
	got := gateTexts(waitGateCalls(t, len(want)))
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("runs after restart %q, want %q", got, want)
	}
	waitCond(t, "queued records removed", func() bool { return len(st.queued()) == 0 })
}
