package dispatch

import (
	"errors"
	"testing"
)

// Legacy (pre-authz, no mandate) convergence: standard work gets a
// conservative inferred mandate backfilled and thereafter obeys
// revocation + policy; privileged (full_access/cursor) legacy work
// is never backfilled into an explicit mandate and resumes only on
// an operator-explicit admission, every time.

func legacyTask(t *testing.T, reg *Registry, idem string, mutate func(*Task)) *Task {
	t.Helper()
	task := mkTask(idem)
	if mutate != nil {
		mutate(task)
	}
	stored, _, err := reg.CreateTask(task)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Transition(stored.ID, StatusPaused, TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.GetMandate(stored.ID); !errors.Is(err, ErrNoMandate) {
		t.Fatalf("precondition: task must start unmandated, err=%v", err)
	}
	return stored
}

// Standard legacy: backfilled inferred/standard at first resume,
// then revocation and policy=off bite exactly like a mandated task.
func TestLegacyStandardBackfillThenRevalidation(t *testing.T) {
	reg := testRegistry(t)
	task := legacyTask(t, reg, "legacy-std", func(tk *Task) { tk.Initiator = "routine" })

	// First revalidation backfills (source from initiator) and the
	// verdict is flagged legacy+backfilled.
	ambient := AdmissionInput{Source: SourceAcceptedChat, InAllowlist: true}
	rv, err := reg.RevalidateMandate(task.ID, ambient)
	if err != nil || !rv.Allowed || !rv.Legacy || !rv.Backfilled {
		t.Fatalf("first legacy revalidation=%+v err=%v", rv, err)
	}
	m, err := reg.GetMandate(task.ID)
	if err != nil || m.Strength != StrengthInferred || m.Scope != ScopeStandard ||
		m.Source != SourceSchedule {
		t.Fatalf("backfilled mandate=%+v err=%v want inferred/standard/schedule", m, err)
	}

	// Revocation now reaches the legacy task: chat unaccepted →
	// ignore → blocked, status/attempts untouched.
	revoked := AdmissionInput{Source: SourceGroupOther, Addressing: true, FullAccess: true}
	before, _ := reg.GetTask(task.ID)
	if _, err := reg.ResumeWithAdmission(task.ID, 3, revoked); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("revoked legacy resume err=%v want ErrResumeBlocked", err)
	}
	after, _ := reg.GetTask(task.ID)
	if after.Status != StatusPaused || after.MaxAttempts != before.MaxAttempts {
		t.Fatalf("blocked legacy resume mutated task: %+v", after)
	}

	// Policy=off blocks both resume entry points.
	if _, err := reg.SetPolicy(AcceptOff, "freeze"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Resume(task.ID, 0); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off legacy Resume err=%v", err)
	}
	op := AdmissionInput{Source: SourceOperatorDM, FullAccess: true}
	if _, err := reg.ResumeWithAdmission(task.ID, 0, op); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off legacy operator resume err=%v", err)
	}

	// Back to auto: ambient inferred standing resumes it.
	if _, err := reg.SetPolicy(AcceptAuto, "go"); err != nil {
		t.Fatal(err)
	}
	if got, err := reg.ResumeWithAdmission(task.ID, 0, ambient); err != nil || got.Status != StatusQueued {
		t.Fatalf("legacy resume after backfill: %+v err=%v", got, err)
	}
}

// Read-only legacy backfills read_only scope; subagent initiator
// labels the source subagent. Strength is inferred either way —
// an operator-initiated legacy task is NOT upgraded to explicit.
func TestLegacyBackfillScopeAndSource(t *testing.T) {
	reg := testRegistry(t)
	ro := legacyTask(t, reg, "legacy-ro", func(tk *Task) {
		tk.ReadOnly = true
		tk.Initiator = "subagent"
	})
	m, created, err := reg.BackfillLegacyMandate(ro.ID)
	if err != nil || !created || m.Scope != ScopeReadOnly ||
		m.Source != SourceSubagent || m.Strength != StrengthInferred {
		t.Fatalf("read-only backfill=%+v created=%v err=%v", m, created, err)
	}
	// Idempotent: second call returns the same mandate, not created.
	m2, created, err := reg.BackfillLegacyMandate(ro.ID)
	if err != nil || created || m2.PolicyVersion != m.PolicyVersion {
		t.Fatalf("second backfill=%+v created=%v err=%v", m2, created, err)
	}

	op := legacyTask(t, reg, "legacy-op", func(tk *Task) { tk.Initiator = "operator" })
	m, _, err = reg.BackfillLegacyMandate(op.ID)
	if err != nil || m.Strength != StrengthInferred || m.Source != SourceAcceptedChat {
		t.Fatalf("operator legacy must backfill inferred, got %+v err=%v", m, err)
	}
}

// Privileged legacy (full_access / cursor): never backfilled, never
// laundered into an explicit mandate. Member-explicit and
// no-admission resumes are blocked; operator-DM explicit resumes
// once and records nothing, so the next resume needs the operator
// again. Policy=off blocks even the operator.
func TestLegacyPrivilegedNeverLaundered(t *testing.T) {
	reg := testRegistry(t)
	full := legacyTask(t, reg, "legacy-full", func(tk *Task) {
		tk.FullAccess = true
		tk.Brief.FullAccess = true
	})
	cursor := legacyTask(t, reg, "legacy-cursor", func(tk *Task) {
		tk.Kind = KindCursor
		tk.FullAccess = true
	})

	for _, task := range []*Task{full, cursor} {
		// Backfill refuses privileged work.
		if m, created, err := reg.BackfillLegacyMandate(task.ID); err != nil || created || m != nil {
			t.Fatalf("privileged backfill=%+v created=%v err=%v want nil/false/nil", m, created, err)
		}
		// No-admission Resume cannot prove an operator ask: blocked.
		if _, err := reg.Resume(task.ID, 0); !errors.Is(err, ErrResumeBlocked) {
			t.Fatalf("privileged legacy Resume err=%v want blocked", err)
		}
		// Member addressing in a full-access accepted chat is
		// explicit but indistinguishable from the operator in a
		// group: blocked.
		member := AdmissionInput{Source: SourceAcceptedChat, InAllowlist: true,
			Addressing: true, FullAccess: true}
		if _, err := reg.ResumeWithAdmission(task.ID, 0, member); !errors.Is(err, ErrResumeBlocked) {
			t.Fatalf("member resume of privileged legacy err=%v want blocked", err)
		}
		// Ambient/bot/subagent standings: blocked.
		for name, cur := range map[string]AdmissionInput{
			"ambient":  {Source: SourceAcceptedChat, InAllowlist: true, FullAccess: true},
			"bot":      {Source: SourceBot, InAllowlist: true, Addressing: true, FullAccess: true},
			"schedule": {Source: SourceSchedule, InAllowlist: true, FullAccess: true},
			"revoked":  {Source: SourceGroupOther, Addressing: true, FullAccess: true},
		} {
			if _, err := reg.ResumeWithAdmission(task.ID, 0, cur); !errors.Is(err, ErrResumeBlocked) {
				t.Fatalf("%s resume of privileged legacy err=%v want blocked", name, err)
			}
		}
		// Operator DM without full_access standing: scope denied.
		opNoFull := AdmissionInput{Source: SourceOperatorDM}
		if _, err := reg.ResumeWithAdmission(task.ID, 0, opNoFull); !errors.Is(err, ErrResumeBlocked) {
			t.Fatalf("operator no-full-access resume err=%v want blocked", err)
		}
		if got, _ := reg.GetTask(task.ID); got.Status != StatusPaused {
			t.Fatalf("blocked privileged resumes mutated status: %s", got.Status)
		}
		if _, err := reg.GetMandate(task.ID); !errors.Is(err, ErrNoMandate) {
			t.Fatalf("privileged legacy must stay unmandated, err=%v", err)
		}
	}

	// Operator-explicit resume works — and records no mandate.
	op := AdmissionInput{Source: SourceOperatorDM, FullAccess: true}
	if got, err := reg.ResumeWithAdmission(full.ID, 0, op); err != nil || got.Status != StatusQueued {
		t.Fatalf("operator resume privileged legacy: %+v err=%v", got, err)
	}
	if _, err := reg.GetMandate(full.ID); !errors.Is(err, ErrNoMandate) {
		t.Fatalf("operator resume must not record a mandate, err=%v", err)
	}
	// Park it again: the next resume needs the operator again.
	if _, err := reg.Transition(full.ID, StatusPaused, TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	member := AdmissionInput{Source: SourceAcceptedChat, InAllowlist: true,
		Addressing: true, FullAccess: true}
	if _, err := reg.ResumeWithAdmission(full.ID, 0, member); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("second member resume err=%v want blocked (no standing authorization)", err)
	}

	// Policy=off blocks even the operator-explicit path.
	if _, err := reg.SetPolicy(AcceptOff, "freeze"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ResumeWithAdmission(cursor.ID, 0, op); !errors.Is(err, ErrResumeBlocked) {
		t.Fatalf("policy off operator resume of cursor legacy err=%v want blocked", err)
	}
	if _, err := reg.GetMandate(cursor.ID); !errors.Is(err, ErrNoMandate) {
		t.Fatalf("cursor legacy must stay unmandated, err=%v", err)
	}
}

// Startup sweep: resumable standard legacy tasks backfill,
// privileged are skipped, queued/terminal tasks are left alone
// (queued may be mid dispatch-attach).
func TestBackfillLegacyMandatesSweep(t *testing.T) {
	reg := testRegistry(t)
	std := legacyTask(t, reg, "sweep-std", nil)
	priv := legacyTask(t, reg, "sweep-priv", func(tk *Task) { tk.FullAccess = true })
	queued, _, err := reg.CreateTask(mkTask("sweep-queued"))
	if err != nil {
		t.Fatal(err)
	}
	done := legacyTask(t, reg, "sweep-done", nil)
	if _, err := reg.Transition(done.ID, StatusQueued, TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.db.Exec(`UPDATE agent_tasks SET status='done' WHERE id=?`, done.ID); err != nil {
		t.Fatal(err)
	}

	backfilled, privileged, err := reg.BackfillLegacyMandates()
	if err != nil || backfilled != 1 || privileged != 1 {
		t.Fatalf("sweep backfilled=%d privileged=%d err=%v want 1/1", backfilled, privileged, err)
	}
	if _, err := reg.GetMandate(std.ID); err != nil {
		t.Fatalf("swept standard mandate: %v", err)
	}
	for _, id := range []string{priv.ID, queued.ID, done.ID} {
		if _, err := reg.GetMandate(id); !errors.Is(err, ErrNoMandate) {
			t.Fatalf("task %s must stay unmandated after sweep, err=%v", id, err)
		}
	}
	// Second sweep is a no-op for the backfilled task.
	backfilled, privileged, err = reg.BackfillLegacyMandates()
	if err != nil || backfilled != 0 || privileged != 1 {
		t.Fatalf("second sweep backfilled=%d privileged=%d err=%v want 0/1", backfilled, privileged, err)
	}
}
