package dispatch

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// Exhaustive admission table: every source × allowlist × addressing
// × fullAccess × verified combination (8*16=128), checked against
// the table in EvaluateAdmission's doc plus cross-cutting
// invariants (fullAccess never raises strength; only operator_dm
// and allowlisted addressing accepted_chat can be explicit).
func TestAdmissionTableExhaustive(t *testing.T) {
	E, I, X := StrengthExplicit, StrengthInferred, StrengthIgnore
	// Index: allowlist*2 + addressing, verified=true.
	want := map[SourceKind][4]Strength{
		SourceOperatorDM:   {E, E, E, E},
		SourceAcceptedChat: {X, I, I, E},
		SourceGroupOther:   {X, X, X, X},
		SourceBot:          {X, X, X, I},
		SourceSchedule:     {X, X, I, I},
		SourcePatrol:       {X, X, I, I},
		SourceWebhook:      {X, X, I, I}, // verified=true; unverified below
		SourceSubagent:     {X, X, I, I},
	}
	combos := 0
	for _, src := range AllSourceKinds {
		for _, allow := range []bool{false, true} {
			for _, addr := range []bool{false, true} {
				idx := 0
				if allow {
					idx += 2
				}
				if addr {
					idx++
				}
				for _, full := range []bool{false, true} {
					for _, verified := range []bool{false, true} {
						combos++
						in := AdmissionInput{Source: src, InAllowlist: allow,
							Addressing: addr, FullAccess: full, Verified: verified}
						got := EvaluateAdmission(in)
						if got.Reason == "" {
							t.Errorf("%+v: empty reason", in)
						}
						exp := want[src][idx]
						if src == SourceWebhook && !verified {
							exp = X // unverified webhook never admitted
						}
						if got.Strength != exp {
							t.Errorf("%+v: strength=%s want %s (%s)", in, got.Strength, exp, got.Reason)
						}
						// Invariant: fullAccess never raises strength.
						inNoFull := in
						inNoFull.FullAccess = false
						if EvaluateAdmission(inNoFull).Strength != got.Strength {
							t.Errorf("%+v: fullAccess changed strength", in)
						}
						// Invariant: explicit only from operator_dm or
						// allowlisted addressing accepted_chat.
						if got.Strength == E && src != SourceOperatorDM &&
							!(src == SourceAcceptedChat && allow && addr) {
							t.Errorf("%+v: unexpected explicit", in)
						}
					}
				}
			}
		}
	}
	if combos != 128 {
		t.Fatalf("combos=%d want 128", combos)
	}
	if got := EvaluateAdmission(AdmissionInput{Source: "bogus", InAllowlist: true, Addressing: true}); got.Strength != X {
		t.Fatalf("unknown source must fail closed, got %s", got.Strength)
	}
}

// Attack path: inferred strength must never carry full_access or
// cursor scope, at the scope check, at mandate creation, and at
// the dispatch guard.
func TestInferredCannotFullAccessOrCursor(t *testing.T) {
	for _, scope := range []Scope{ScopeFullAccess, ScopeCursor, ScopePayment} {
		if ok, _ := AuthorizeScope(StrengthInferred, scope, true); ok {
			t.Errorf("inferred+%s must be denied even with fullAccess chat", scope)
		}
	}
	if ok, _ := AuthorizeScope(StrengthExplicit, ScopeCursor, false); ok {
		t.Error("explicit without full_access chat must not carry cursor")
	}
	if ok, _ := AuthorizeScope(StrengthExplicit, ScopeCursor, true); !ok {
		t.Error("explicit+full_access must carry cursor")
	}
	if ok, _ := AuthorizeScope(StrengthIgnore, ScopeReadOnly, true); ok {
		t.Error("ignore must authorize nothing")
	}

	brief := Brief{Goal: "g", DoneCriteria: "d", OutputFormat: "o", FullAccess: true}
	inferred := AdmissionInput{Source: SourcePatrol, InAllowlist: true, FullAccess: true}
	if _, err := GuardDispatch(GuardInput{Brief: brief, ParentFullAccess: true,
		Admission: &inferred}); err == nil {
		t.Fatal("guard must refuse inferred full_access brief")
	}
	brief.FullAccess = false
	if _, err := GuardDispatch(GuardInput{Brief: brief, ParentFullAccess: true,
		Admission: &inferred, TaskKind: KindCursor}); err == nil {
		t.Fatal("guard must refuse inferred cursor dispatch")
	}
	ignored := AdmissionInput{Source: SourceGroupOther, Addressing: true}
	if _, err := GuardDispatch(GuardInput{Brief: brief, Admission: &ignored}); err == nil {
		t.Fatal("guard must refuse ignore admission")
	}
	explicit := AdmissionInput{Source: SourceOperatorDM, FullAccess: true}
	brief.FullAccess = true
	if _, err := GuardDispatch(GuardInput{Brief: brief, ParentFullAccess: true,
		Admission: &explicit, TaskKind: KindCursor}); err != nil {
		t.Fatalf("explicit+full_access cursor must pass guard: %v", err)
	}
}

func TestPolicyVersioningAndMandateImmutability(t *testing.T) {
	reg := testRegistry(t)
	p, err := reg.CurrentPolicy()
	if err != nil || p.Version != 0 || p.AcceptMode != AcceptAuto {
		t.Fatalf("default policy=%+v err=%v", p, err)
	}
	if _, err := reg.SetPolicy("bogus", ""); err == nil {
		t.Fatal("invalid accept_mode must be refused")
	}
	p1, _ := reg.SetPolicy(AcceptObserve, "rollout")
	p2, _ := reg.SetPolicy(AcceptAuto, "go")
	if p1.Version != 1 || p2.Version != 2 {
		t.Fatalf("versions must increase: %d then %d", p1.Version, p2.Version)
	}
	if cur, _ := reg.CurrentPolicy(); cur.Version != 2 || cur.AcceptMode != AcceptAuto {
		t.Fatalf("current=%+v", cur)
	}

	task, _, err := reg.CreateTask(mkTask("mandate-1"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := reg.CreateMandate(Mandate{TaskID: task.ID, Strength: StrengthInferred,
		Source: SourcePatrol, Scope: ScopeStandard})
	if err != nil {
		t.Fatal(err)
	}
	if m.PolicyVersion != 2 {
		t.Fatalf("mandate policy_version=%d want current 2", m.PolicyVersion)
	}
	// Duplicate write rejected even when identical.
	if _, err := reg.CreateMandate(*m); !errors.Is(err, ErrMandateExists) {
		t.Fatalf("duplicate mandate err=%v want ErrMandateExists", err)
	}
	// Raw SQL cannot rewrite or delete it either (triggers).
	if _, err := reg.DB().Exec(`UPDATE dispatch_mandates SET strength='explicit' WHERE task_id=?`, task.ID); err == nil {
		t.Fatal("raw UPDATE on mandate must be aborted by trigger")
	}
	if _, err := reg.DB().Exec(`DELETE FROM dispatch_mandates WHERE task_id=?`, task.ID); err == nil {
		t.Fatal("raw DELETE on mandate must be aborted by trigger")
	}
	if got, _ := reg.GetMandate(task.ID); got.Strength != StrengthInferred {
		t.Fatalf("mandate mutated: %+v", got)
	}
	// Refused at the door: ignore strength, inferred+full_access,
	// payment scope, unknown task, future policy version.
	task2, _, _ := reg.CreateTask(mkTask("mandate-2"))
	for _, bad := range []Mandate{
		{TaskID: task2.ID, Strength: StrengthIgnore, Source: SourcePatrol},
		{TaskID: task2.ID, Strength: StrengthInferred, Source: SourcePatrol, Scope: ScopeFullAccess},
		{TaskID: task2.ID, Strength: StrengthExplicit, Source: SourceOperatorDM, Scope: ScopePayment},
		{TaskID: "sub_missing", Strength: StrengthExplicit, Source: SourceOperatorDM},
		{TaskID: task2.ID, Strength: StrengthExplicit, Source: SourceOperatorDM, PolicyVersion: 99},
		{TaskID: task2.ID, Strength: StrengthExplicit, Source: "bogus"},
	} {
		if _, err := reg.CreateMandate(bad); err == nil {
			t.Errorf("mandate %+v must be refused", bad)
		}
	}
	if _, err := reg.GetMandate(task2.ID); !errors.Is(err, ErrNoMandate) {
		t.Fatalf("refused mandates must not persist, err=%v", err)
	}
}

// Attack path: authorization revoked / downgraded / policy off
// after dispatch must block resume, changing nothing.
func TestResumeRevalidationBlocksRevoked(t *testing.T) {
	reg := testRegistry(t)
	task, _, _ := reg.CreateTask(mkTask("resume-1"))
	if _, err := reg.CreateMandate(Mandate{TaskID: task.ID, Strength: StrengthExplicit,
		Source: SourceAcceptedChat, Scope: ScopeFullAccess}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Transition(task.ID, StatusPaused, TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	valid := AdmissionInput{Source: SourceAcceptedChat, InAllowlist: true, Addressing: true, FullAccess: true}
	blocked := map[string]AdmissionInput{
		"revoked (chat no longer accepted)": {Source: SourceGroupOther, Addressing: true, FullAccess: true},
		"downgraded to inferred":            {Source: SourceAcceptedChat, InAllowlist: true, FullAccess: true},
		"scope loss (full_access removed)":  {Source: SourceAcceptedChat, InAllowlist: true, Addressing: true},
		"bot trying to resume explicit":     {Source: SourceBot, InAllowlist: true, Addressing: true, FullAccess: true},
	}
	for name, cur := range blocked {
		before, _ := reg.GetTask(task.ID)
		if _, err := reg.ResumeWithAdmission(task.ID, 5, cur); !errors.Is(err, ErrResumeBlocked) {
			t.Errorf("%s: err=%v want ErrResumeBlocked", name, err)
		}
		after, _ := reg.GetTask(task.ID)
		if after.Status != StatusPaused || after.MaxAttempts != before.MaxAttempts {
			t.Errorf("%s: blocked resume mutated task: status=%s maxAttempts %d->%d",
				name, after.Status, before.MaxAttempts, after.MaxAttempts)
		}
	}
	// Valid standing resumes.
	if got, err := reg.ResumeWithAdmission(task.ID, 0, valid); err != nil || got.Status != StatusQueued {
		t.Fatalf("valid resume: %+v err=%v", got, err)
	}
	if _, err := reg.Transition(task.ID, StatusPaused, TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	// Policy off blocks even the legacy Resume entry point and even
	// an operator-explicit revalidation.
	if _, err := reg.SetPolicy(AcceptOff, "freeze"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Resume(task.ID, 0); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off legacy Resume err=%v", err)
	}
	op := AdmissionInput{Source: SourceOperatorDM, FullAccess: true}
	if _, err := reg.ResumeWithAdmission(task.ID, 0, op); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off operator Resume err=%v", err)
	}
	// Legacy task without mandate: no compatibility pass any more.
	// Policy=off blocks its resume too, and the attempt backfills a
	// conservative inferred mandate so revocation/policy apply from
	// then on (see authz_legacy_test.go for the full matrix).
	legacy, _, _ := reg.CreateTask(mkTask("resume-legacy"))
	_, _ = reg.Transition(legacy.ID, StatusPaused, TransitionOpts{})
	if _, err := reg.Resume(legacy.ID, 0); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off legacy Resume err=%v want ErrResumeBlocked", err)
	}
	if m, err := reg.GetMandate(legacy.ID); err != nil ||
		m.Strength != StrengthInferred || m.Scope != ScopeStandard {
		t.Fatalf("legacy backfilled mandate=%+v err=%v want inferred/standard", m, err)
	}
	// Observe does not block resume of already-mandated work.
	if _, err := reg.SetPolicy(AcceptObserve, "watch"); err != nil {
		t.Fatal(err)
	}
	if got, err := reg.ResumeWithAdmission(task.ID, 0, valid); err != nil || got.Status != StatusQueued {
		t.Fatalf("observe resume: %+v err=%v", got, err)
	}
	if got, err := reg.Resume(legacy.ID, 0); err != nil || got.Status != StatusQueued {
		t.Fatalf("legacy resume under observe: %+v err=%v", got, err)
	}
	// Revalidation verdict shape for legacy.
	rv, err := reg.RevalidateMandate(legacy.ID, valid)
	if err != nil || !rv.Allowed {
		t.Fatalf("legacy revalidation=%+v err=%v", rv, err)
	}
}

// Observe mode: would-accept decisions recorded, nothing executes;
// the patrol reservation path is gated the same way and consumes
// neither slot nor cap while observing.
func TestObserveModeRecordsButDoesNotExecute(t *testing.T) {
	reg := testRegistry(t)
	if _, err := reg.SetPolicy(AcceptObserve, "observe first"); err != nil {
		t.Fatal(err)
	}
	patrol := AdmissionInput{Source: SourcePatrol, InAllowlist: true}
	gate, err := reg.GateAcceptance(patrol, "a1", 100, "slot-1", "patrol x")
	if err != nil || gate.Proceed || !gate.Decision.WouldAccept {
		t.Fatalf("observe gate=%+v err=%v", gate, err)
	}
	// Same slot ticking again records once.
	if _, err := reg.GateAcceptance(patrol, "a1", 100, "slot-1", "patrol x"); err != nil {
		t.Fatal(err)
	}
	decisions, _ := reg.ListDecisions("a1", 10)
	if len(decisions) != 1 {
		t.Fatalf("decisions=%d want 1 (deduped)", len(decisions))
	}
	// Unverified webhook would not accept even in observe.
	gate, _ = reg.GateAcceptance(AdmissionInput{Source: SourceWebhook, InAllowlist: true},
		"a1", 100, "slot-2", "webhook")
	if gate.Proceed || gate.Decision.WouldAccept {
		t.Fatalf("unverified webhook gate=%+v", gate)
	}
	// Patrol reservation under observe: no reservation, no task,
	// decision recorded; flipping to auto in the same slot works.
	item, err := reg.AddWatchItem(&WatchItem{AccountID: "a1", ChatID: 100,
		Title: "巡檢", Prompt: "檢查", IntervalHours: 6, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	if res, capped, ok := reg.ReservePatrol(item, now, 3); ok || capped || res != nil {
		t.Fatalf("observe ReservePatrol res=%v capped=%v ok=%v", res, capped, ok)
	}
	if tasks, _ := reg.ListTasks("a1", 0, 10); len(tasks) != 0 {
		t.Fatalf("observe must create no executable task, got %d", len(tasks))
	}
	if n := reg.ProactiveCountToday("a1", ProactiveDate(now)); n != 0 {
		t.Fatalf("observe must not consume proactive cap, count=%d", n)
	}
	found := false
	decisions, _ = reg.ListDecisions("a1", 10)
	for _, d := range decisions {
		if d.Source == SourcePatrol && d.WouldAccept && d.AcceptMode == AcceptObserve {
			found = true
		}
	}
	if !found {
		t.Fatalf("observe patrol decision not recorded: %+v", decisions)
	}
	if _, err := reg.SetPolicy(AcceptAuto, "go"); err != nil {
		t.Fatal(err)
	}
	res, _, ok := reg.ReservePatrol(item, now, 3)
	if !ok || res == nil {
		t.Fatal("auto ReservePatrol in same slot after observe must succeed")
	}
	// Off: gate refuses and would_accept=false.
	if _, err := reg.SetPolicy(AcceptOff, "stop"); err != nil {
		t.Fatal(err)
	}
	gate, _ = reg.GateAcceptance(patrol, "a1", 100, "slot-3", "patrol")
	if gate.Proceed || gate.Decision.WouldAccept {
		t.Fatalf("off gate=%+v", gate)
	}
}

// Subscription ownership, context-only (no authority), handback.
func TestFollowUpOwnershipContextOnlyHandback(t *testing.T) {
	reg := testRegistry(t)
	owned, _, _ := reg.CreateTask(mkTask("follow-owned"))
	ctxTask, _, _ := reg.CreateTask(mkTask("follow-ctx"))
	if _, err := reg.AddSubscription(Subscription{ChatID: 100, TaskID: owned.ID, Owner: 7}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddSubscription(Subscription{ChatID: 100, TaskID: ctxTask.ID, Owner: 8, ContextOnly: true}); err != nil {
		t.Fatal(err)
	}
	// Owner routes as authorized steer.
	route, _ := reg.RouteFollowUp(100, 7, "補充一下需求")
	if route.Action != FollowUpActionRoute || route.TaskID != owned.ID || !route.Authorized {
		t.Fatalf("owner route=%+v", route)
	}
	// Stranger gets context-only attachment, no authority.
	route, _ = reg.RouteFollowUp(100, 9, "我也補充")
	if route.Action != FollowUpActionContextOnly || route.TaskID != ctxTask.ID || route.Authorized {
		t.Fatalf("stranger route=%+v", route)
	}
	// Context-only grants its own owner no authority either.
	solo, _, _ := reg.CreateTask(mkTask("follow-solo"))
	_, _ = reg.AddSubscription(Subscription{ChatID: 300, TaskID: solo.ID, Owner: 7, ContextOnly: true})
	route, _ = reg.RouteFollowUp(300, 7, "改需求")
	if route.Action != FollowUpActionContextOnly || route.Authorized {
		t.Fatalf("context-only owner route=%+v", route)
	}
	// Non-owner with only an owned subscription: handback.
	route, _ = reg.RouteFollowUp(100, 9, "取消它")
	// (chat 100 also has a context sub, so this is context-only;
	// use a clean chat for the pure handback case)
	other, _, _ := reg.CreateTask(mkTask("follow-other"))
	_, _ = reg.AddSubscription(Subscription{ChatID: 200, TaskID: other.ID, Owner: 7})
	route, _ = reg.RouteFollowUp(200, 9, "取消它")
	if route.Action != FollowUpActionHandback || !route.Handback || route.Authorized {
		t.Fatalf("non-owner route=%+v", route)
	}
	// Owner declaring new work hands back instead of riding the
	// old task's mandate.
	route, _ = reg.RouteFollowUp(200, 7, "這是新任務，另外開一個")
	if route.Action != FollowUpActionHandback || route.Authorized {
		t.Fatalf("out-of-scope route=%+v", route)
	}
	// No subscription / empty / terminal task.
	route, _ = reg.RouteFollowUp(999, 7, "hello")
	if route.Action != FollowUpActionHandback {
		t.Fatalf("no-sub route=%+v", route)
	}
	route, _ = reg.RouteFollowUp(200, 7, "  ")
	if route.Action != FollowUpActionIgnore {
		t.Fatalf("empty route=%+v", route)
	}
	_, _ = reg.Transition(other.ID, StatusCancelled, TransitionOpts{})
	route, _ = reg.RouteFollowUp(200, 7, "補充")
	if route.Action != FollowUpActionHandback {
		t.Fatalf("terminal-sub route=%+v", route)
	}
}

// Human-reserved slot: background work cannot occupy every slot,
// and ClaimNext skips queued background work to claim the human.
func TestHumanReservedWorkerSlot(t *testing.T) {
	reg := testRegistry(t)
	mk := func(idem, initiator string, priority int) *Task {
		task := mkTask(idem)
		task.Initiator = initiator
		task.Priority = priority
		stored, _, err := reg.CreateTask(task)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	bg1 := mk("slot-bg1", "heartbeat", 10)
	bg2 := mk("slot-bg2", "routine", 9)
	human := mk("slot-human", "operator", -1) // lowest priority, queued last
	claimed, err := reg.ClaimNext(2, time.Hour)
	if err != nil || claimed == nil || claimed.ID != bg1.ID {
		t.Fatalf("first claim=%v err=%v want bg1", claimed, err)
	}
	// Second slot is reserved: bg2 must be skipped for the human.
	claimed, err = reg.ClaimNext(2, time.Hour)
	if err != nil || claimed == nil || claimed.ID != human.ID {
		t.Fatalf("second claim=%v err=%v want human (reserved slot)", claimed, err)
	}
	if claimed, _ = reg.ClaimNext(2, time.Hour); claimed != nil {
		t.Fatalf("cap full, claimed %s", claimed.ID)
	}
	if _, ok, _ := reg.ClaimTask(bg2.ID, 2, time.Hour); ok {
		t.Fatal("bg2 must not take a slot while cap is full of bg+human")
	}

	// Specific claim: background cannot take the reserved slot
	// while a human task waits, even when a slot is free.
	reg2 := testRegistry(t)
	b1 := mkTask("slot2-bg1")
	b1.Initiator = "heartbeat"
	b1, _, _ = reg2.CreateTask(b1)
	b2 := mkTask("slot2-bg2")
	b2.Initiator = "heartbeat"
	b2, _, _ = reg2.CreateTask(b2)
	h := mkTask("slot2-human")
	h.Initiator = "person"
	h, _, _ = reg2.CreateTask(h)
	if _, ok, _ := reg2.ClaimTask(b1.ID, 2, time.Hour); !ok {
		t.Fatal("bg1 claim must succeed")
	}
	if _, ok, _ := reg2.ClaimTask(b2.ID, 2, time.Hour); ok {
		t.Fatal("bg2 must not occupy the reserved last slot")
	}
	if _, ok, _ := reg2.ClaimTask(h.ID, 2, time.Hour); !ok {
		t.Fatal("human must claim the reserved slot")
	}

	// Cap=1 starvation guard: background alone may run; with a
	// human waiting, the single slot is the human's.
	reg3 := testRegistry(t)
	only := mkTask("slot3-bg")
	only.Initiator = "heartbeat"
	only, _, _ = reg3.CreateTask(only)
	if claimed, _ := reg3.ClaimNext(1, time.Hour); claimed == nil || claimed.ID != only.ID {
		t.Fatalf("cap=1 background alone must run, claimed=%v", claimed)
	}
	reg4 := testRegistry(t)
	bg := mkTask("slot4-bg")
	bg.Initiator, bg.Priority = "heartbeat", 10
	bg, _, _ = reg4.CreateTask(bg)
	hu := mkTask("slot4-human")
	hu.Initiator, hu.Priority = "operator", -1
	hu, _, _ = reg4.CreateTask(hu)
	if claimed, _ := reg4.ClaimNext(1, time.Hour); claimed == nil || claimed.ID != hu.ID {
		t.Fatalf("cap=1 with human waiting must claim human, claimed=%v", claimed)
	}
	// Pure rule spot checks.
	if ok, _ := CanClaimSlot("heartbeat", 1, 1, 2, false); ok {
		t.Error("background at cap-1 non-human occupancy must be refused")
	}
	if ok, _ := CanClaimSlot("operator", 1, 1, 2, false); !ok {
		t.Error("human must be admitted to reserved slot")
	}
	if ok, _ := CanClaimSlot("subagent", 1, 1, 2, false); ok {
		t.Error("subagent-nested work is non-human for the reserve")
	}
}

func TestAckCap(t *testing.T) {
	long := strings.Repeat("收", 150)
	ack := TruncateAck(long)
	if n := len([]rune(ack)); n > AckMaxRunes {
		t.Fatalf("ack runes=%d cap=%d", n, AckMaxRunes)
	}
	if !strings.HasSuffix(ack, "…") {
		t.Fatalf("truncated ack must end with ellipsis: %q", ack)
	}
	if got := TruncateAck("收到\n\n開工了  做完跟你說"); got != "收到 開工了 做完跟你說" {
		t.Fatalf("ack must collapse to one line: %q", got)
	}
	if got := TruncateAck("短 ack"); got != "短 ack" {
		t.Fatalf("short ack changed: %q", got)
	}
	if route := PreRoute("背景查一下這個"); route.Mode != RouteDispatch ||
		len([]rune(route.Ack)) > AckMaxRunes || route.Ack == "" {
		t.Fatalf("PreRoute ack=%q mode=%s", route.Ack, route.Mode)
	}
}

// ListPolicies: newest first, limit honored, implicit default v0
// excluded, unknown stored mode fails closed to off.
func TestListPolicies(t *testing.T) {
	reg := testRegistry(t)
	if got, err := reg.ListPolicies(0); err != nil || len(got) != 0 {
		t.Fatalf("empty history: %v err=%v", got, err)
	}
	if _, err := reg.SetPolicy(AcceptObserve, "rollout"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.SetPolicy(AcceptObserve, "re-confirm"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.SetPolicy(AcceptOff, "freeze"); err != nil {
		t.Fatal(err)
	}
	got, err := reg.ListPolicies(0)
	if err != nil || len(got) != 3 {
		t.Fatalf("history len=%d err=%v", len(got), err)
	}
	if got[0].Version != 3 || got[0].AcceptMode != AcceptOff ||
		got[1].Version != 2 || got[2].Version != 1 ||
		got[2].Note != "rollout" {
		t.Fatalf("history order/content: %+v", got)
	}
	if got, err := reg.ListPolicies(2); err != nil || len(got) != 2 || got[1].Version != 2 {
		t.Fatalf("limited history: %+v err=%v", got, err)
	}
	// Corrupt row: reported as off, never auto.
	if _, err := reg.db.Exec(`INSERT INTO dispatch_policies(version,accept_mode,updated_at,note)
		VALUES(4,'bogus','2027-01-01T00:00:00Z','corrupt')`); err != nil {
		t.Fatal(err)
	}
	got, err = reg.ListPolicies(1)
	if err != nil || len(got) != 1 || got[0].AcceptMode != AcceptOff ||
		!strings.Contains(got[0].Note, "treated as off") {
		t.Fatalf("corrupt mode must fail closed: %+v err=%v", got, err)
	}
}
