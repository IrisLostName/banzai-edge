package fsm

import (
	"testing"
	"time"
)

var t0 = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func testPolicy() Policy {
	return Policy{
		MinHealthy:         1,
		MaxConcurrentBoots: 1,
		MaxAge:             4 * time.Hour,
		HardMaxAge:         8 * time.Hour,
		BootTimeout:        5 * time.Minute,
		DrainTimeout:       30 * time.Second,
		RetryBackoff:       1 * time.Minute,
		HealthFailWindow:   5 * time.Minute,
		MaxBootFailures:    3,
		ReinfectWindow:     15 * time.Minute,
		ReinfectLimit:      2,
		AutoRollback:       false,
		MassTriggerCount:   2,
		MassTriggerWindow:  10 * time.Minute,
	}
}

// settle plays a well-behaved executor and node for every ActPowerCycle:
// plug cycle confirms 10s later, then node enrolls and passes health checks 50s later.
func settle(f *Fleet, acts []Action, at time.Time) time.Time {
	for len(acts) > 0 {
		var next []Action
		for _, a := range acts {
			if a.Kind != ActPowerCycle {
				continue
			}
			at = at.Add(10 * time.Second)
			next = append(next, f.Step(Event{Kind: EvPowerCycled, Node: a.Node, At: at})...)
			at = at.Add(50 * time.Second)
			next = append(next, f.Step(Event{Kind: EvEnrolled, Node: a.Node, At: at})...)
			next = append(next, f.Step(Event{Kind: EvHealthOK, Node: a.Node, At: at})...)
		}
		acts = next
	}
	return at
}

func upFleet(t *testing.T, p Policy) (*Fleet, time.Time) {
	t.Helper()
	f := NewFleet(p, "v1", "a", "b")
	at := settle(f, f.Step(Event{Kind: EvTick, At: t0}), t0)
	for _, n := range f.Nodes {
		if n.State != Healthy {
			t.Fatalf("node %s is %s after bring-up", n.ID, n.State)
		}
	}
	return f, at
}

// has reports whether acts contains an action of kind k for node id ("" = any node).
func has(acts []Action, k ActionKind, id NodeID) bool {
	for _, a := range acts {
		if a.Kind == k && (id == "" || a.Node == id) {
			return true
		}
	}
	return false
}

func countActions(acts []Action, k ActionKind, id NodeID) int {
	c := 0
	for _, a := range acts {
		if a.Kind == k && (id == "" || a.Node == id) {
			c++
		}
	}
	return c
}

func trigger(f *Fleet, id NodeID, at time.Time) []Action {
	return f.Step(Event{Kind: EvTrigger, Node: id, Source: SrcGateway, At: at})
}

func TestIsolationIgnoresBudget(t *testing.T) {
	p := testPolicy()
	p.MassTriggerCount = 99
	f, at := upFleet(t, p)

	acts := trigger(f, "a", at.Add(time.Hour))
	if !has(acts, ActIsolate, "a") || f.Nodes["a"].State != PowerCycling {
		t.Fatalf("a not isolated/power-cycling: state=%s acts=%+v", f.Nodes["a"].State, acts)
	}
	// b is the last healthy node; it is isolated anyway (and waits in Isolated since MaxConcurrentBoots=1).
	acts = trigger(f, "b", at.Add(time.Hour+time.Second))
	if !has(acts, ActIsolate, "b") || f.Nodes["b"].State != Isolated {
		t.Fatalf("b not isolated: state %s, %+v", f.Nodes["b"].State, acts)
	}
	if !f.Maintenance || !has(acts, ActMaintenance, "") {
		t.Fatalf("expected maintenance page with zero healthy nodes")
	}
}

func TestCrossReportIsolatesReporter(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	acts := f.Step(Event{Kind: EvTrigger, Node: "b", Source: SrcInNode, Reporter: "a", At: at.Add(time.Hour)})
	if !has(acts, ActIsolate, "a") || has(acts, ActIsolate, "b") {
		t.Fatalf("expected only reporter a isolated: %+v", acts)
	}
	if f.Nodes["b"].State != Healthy {
		t.Fatalf("b should stay healthy, is %s", f.Nodes["b"].State)
	}
}

func TestRotationRespectsBudget(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	at = t0.Add(4*time.Hour + 5*time.Minute) // both nodes due

	acts := f.Step(Event{Kind: EvTick, At: at})
	if !has(acts, ActDrain, "a") || has(acts, ActDrain, "b") {
		t.Fatalf("expected only oldest node a to drain: %+v", acts)
	}
	if acts = f.Step(Event{Kind: EvTick, At: at.Add(time.Second)}); has(acts, ActDrain, "b") {
		t.Fatalf("second voluntary disruption while a is draining")
	}
	acts = f.Step(Event{Kind: EvDrained, Node: "a", At: at.Add(2 * time.Second)})
	if !has(acts, ActIsolate, "a") || !has(acts, ActPowerCycle, "a") {
		t.Fatalf("drained node should be isolated and power-cycled: %+v", acts)
	}
	at = settle(f, acts, at.Add(2*time.Second))
	if acts = f.Step(Event{Kind: EvTick, At: at}); !has(acts, ActDrain, "b") {
		t.Fatalf("b should rotate once a is back: %+v", acts)
	}
}

// Regression test for C4: HardMaxAge must override both MinHealthy and other in-flight boots.
func TestDwellCeilingOverridesBudgetAndInFlightBoot(t *testing.T) {
	p := testPolicy()
	p.MinHealthy = 2
	f, _ := upFleet(t, p)

	if acts := f.Step(Event{Kind: EvTick, At: t0.Add(5 * time.Hour)}); has(acts, ActDrain, "") || has(acts, ActIsolate, "") {
		t.Fatalf("rotation should wait for budget before HardMaxAge: %+v", acts)
	}

	// Put node a into Booting right before node b hits HardMaxAge.
	f.Nodes["a"].State = Booting
	f.Nodes["a"].BootStartedAt = t0.Add(7*time.Hour + 59*time.Minute)

	// Approaching HardMaxAge (within DrainTimeout) starts drain even while a is Booting.
	drainAt := f.Nodes["b"].AdmittedAt.Add(p.HardMaxAge - p.DrainTimeout)
	acts := f.Step(Event{Kind: EvTick, At: drainAt})
	if !has(acts, ActDrain, "b") || !has(acts, ActAlert, "b") {
		t.Fatalf("approaching HardMaxAge should drain b despite a Booting: %+v", acts)
	}

	// Past HardMaxAge forces immediate isolation even if another node is still Booting.
	f2, _ := upFleet(t, p)
	f2.Nodes["a"].State = Booting
	f2.Nodes["a"].BootStartedAt = t0.Add(7*time.Hour + 59*time.Minute)
	overAt := f2.Nodes["b"].AdmittedAt.Add(p.HardMaxAge)
	acts = f2.Step(Event{Kind: EvTick, At: overAt})
	if !has(acts, ActIsolate, "b") || !has(acts, ActAlert, "b") {
		t.Fatalf("HardMaxAge must force immediate isolation of b despite a Booting: %+v", acts)
	}
	if f2.Nodes["b"].State == Healthy || f2.Nodes["b"].State == Draining {
		t.Fatalf("b must not stay Healthy or Draining past HardMaxAge, got %s", f2.Nodes["b"].State)
	}
}

// Regression test for C2: burst of triggers from one incident must not double-count as reinfection.
func TestBurstTriggersDoNotFalseReinfect(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	incidentAt := at.Add(2 * time.Hour)

	acts1 := trigger(f, "a", incidentAt)
	acts2 := trigger(f, "a", incidentAt.Add(time.Millisecond))
	acts3 := trigger(f, "a", incidentAt.Add(2*time.Millisecond))

	if f.Reinfections["v1"] != 0 {
		t.Fatalf("burst triggers falsely counted as reinfections: %d", f.Reinfections["v1"])
	}
	if f.Mode != Normal || f.Tainted["v1"] {
		t.Fatalf("burst triggers caused false taint/lockdown: mode=%v tainted=%v", f.Mode, f.Tainted)
	}
	totalCycles := countActions(acts1, ActPowerCycle, "a") +
		countActions(acts2, ActPowerCycle, "a") +
		countActions(acts3, ActPowerCycle, "a")
	if totalCycles != 1 {
		t.Fatalf("expected exactly 1 ActPowerCycle, got %d", totalCycles)
	}

	// Even a delayed buffered trigger stamped before EvPowerCycled must be ignored once Booting.
	cycleDoneAt := incidentAt.Add(15 * time.Second)
	f.Step(Event{Kind: EvPowerCycled, Node: "a", At: cycleDoneAt})
	f.Step(Event{Kind: EvTrigger, Node: "a", Source: SrcGateway, At: incidentAt.Add(5 * time.Second)})
	if f.Reinfections["v1"] != 0 || f.Nodes["a"].State != Booting {
		t.Fatalf("stale pre-power-cycle trigger should be ignored: state=%s reinfections=%d",
			f.Nodes["a"].State, f.Reinfections["v1"])
	}
}

// Regression test for C3: smart-plug failure keeps node Isolated and refuses premature enrollment.
func TestPowerCycleFailStaysIsolatedAndBlocksEnroll(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	at = at.Add(time.Hour)

	acts := trigger(f, "a", at)
	if !has(acts, ActPowerCycle, "a") || f.Nodes["a"].State != PowerCycling {
		t.Fatalf("expected a in PowerCycling, got %s", f.Nodes["a"].State)
	}

	// Compromised node attempts to enroll before EvPowerCycled -> must be ignored.
	f.Step(Event{Kind: EvEnrolled, Node: "a", At: at.Add(time.Second)})
	f.Step(Event{Kind: EvHealthOK, Node: "a", At: at.Add(2 * time.Second)})
	if f.Nodes["a"].State != PowerCycling {
		t.Fatalf("un-rebooted node must not advance out of PowerCycling, got %s", f.Nodes["a"].State)
	}

	// Smart plug unreachable -> node stays Isolated (no hot-loop retry) and alerts.
	acts = f.Step(Event{Kind: EvPowerCycleFail, Node: "a", At: at.Add(3 * time.Second)})
	if f.Nodes["a"].State != Isolated || !has(acts, ActIsolate, "a") || !has(acts, ActAlert, "a") {
		t.Fatalf("plug fail should keep a Isolated with alert: state=%s acts=%+v", f.Nodes["a"].State, acts)
	}
	if has(acts, ActPowerCycle, "a") {
		t.Fatalf("plug fail must respect RetryBackoff instead of hot-looping: %+v", acts)
	}

	// Repeated plug failures eventually hold the node.
	for i := 0; i < 2; i++ {
		at = at.Add(2 * time.Minute)
		acts = f.Step(Event{Kind: EvTick, At: at})
		if !has(acts, ActPowerCycle, "a") {
			t.Fatalf("retry %d should issue ActPowerCycle after backoff", i+2)
		}
		acts = f.Step(Event{Kind: EvPowerCycleFail, Node: "a", At: at.Add(time.Second)})
	}
	if f.Nodes["a"].State != Held || !has(acts, ActPowerOff, "a") {
		t.Fatalf("expected Held after MaxBootFailures plug failures, got %s", f.Nodes["a"].State)
	}
}

func TestReinfectionTaintsAndRollsBackWhenEnabled(t *testing.T) {
	p := testPolicy()
	p.AutoRollback = true
	f := NewFleet(p, "v1", "a", "b")
	acts := f.Step(Event{Kind: EvPublishImage, Image: "v2", At: t0})
	at := settle(f, acts, t0)
	for _, id := range []NodeID{"a", "b"} {
		if f.Nodes[id].State != Healthy || f.Nodes[id].Image != "v2" {
			t.Fatalf("node %s expected Healthy on v2, got %s on %s", id, f.Nodes[id].State, f.Nodes[id].Image)
		}
	}

	// a is compromised within ReinfectWindow of admission, twice.
	at = settle(f, trigger(f, "a", at.Add(time.Minute)), at.Add(time.Minute))
	trigger(f, "a", at.Add(time.Minute))

	if !f.Tainted["v2"] || f.CurrentImage != "v1" {
		t.Fatalf("expected v2 tainted and rollback to v1; current=%s tainted=%v", f.CurrentImage, f.Tainted)
	}
	if f.Mode != Normal {
		t.Fatalf("single-node reinfection with AutoRollback enabled should not lock down")
	}
	if !f.Nodes["b"].RotateAt.IsZero() {
		t.Fatalf("b still runs tainted v2 and should be due for rotation")
	}
}

// Regression test for M4: default AutoRollback=false taints into Lockdown instead of downgrading.
func TestReinfectionDefaultLocksDownInsteadOfRollback(t *testing.T) {
	p := testPolicy() // AutoRollback is false by default
	f := NewFleet(p, "v1", "a", "b")
	at := settle(f, f.Step(Event{Kind: EvPublishImage, Image: "v2", At: t0}), t0)

	at = settle(f, trigger(f, "a", at.Add(time.Minute)), at.Add(time.Minute))
	acts := trigger(f, "a", at.Add(time.Minute))

	if !f.Tainted["v2"] || f.CurrentImage != "v2" {
		t.Fatalf("expected v2 tainted without rollback; current=%s tainted=%v", f.CurrentImage, f.Tainted)
	}
	if f.Mode != Lockdown || !f.Maintenance {
		t.Fatalf("expected Lockdown + maintenance when AutoRollback=false; mode=%v maint=%v", f.Mode, f.Maintenance)
	}
	for _, id := range []NodeID{"a", "b"} {
		if f.Nodes[id].State != Held || !has(acts, ActPowerOff, id) {
			t.Fatalf("node %s should be Held + powered off in Lockdown; state=%s acts=%+v", id, f.Nodes[id].State, acts)
		}
	}
}

// Regression test for H1 & M4: default AutoRollback=false taints into Lockdown and isolates Healthy peers too.
func TestLockdownContainsHealthyNodes(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	// Trigger a at t+1h, let it reboot to Healthy 1m later, then trigger b within MassTriggerWindow.
	at = at.Add(time.Hour)
	at = settle(f, trigger(f, "a", at), at)
	if f.Nodes["a"].State != Healthy {
		t.Fatalf("a should be Healthy before b triggers, got %s", f.Nodes["a"].State)
	}
	acts := trigger(f, "b", at.Add(2*time.Minute))

	if f.Mode != Lockdown {
		t.Fatalf("expected Lockdown on 2 distinct triggers within window")
	}
	for _, id := range []NodeID{"a", "b"} {
		if f.Nodes[id].State != Held || !has(acts, ActIsolate, id) || !has(acts, ActPowerOff, id) {
			t.Fatalf("%s must be isolated, powered off, and Held in Lockdown; state=%s acts=%+v",
				id, f.Nodes[id].State, acts)
		}
	}
	if has(acts, ActPowerCycle, "") || !f.Maintenance || !has(acts, ActMaintenance, "") {
		t.Fatalf("Lockdown must boot nothing and enable maintenance page: %+v", acts)
	}

	acts = f.Step(Event{Kind: EvOperatorRelease, At: at.Add(time.Hour)})
	if f.Mode != Normal || !has(acts, ActPowerCycle, "") {
		t.Fatalf("operator release should resume booting: %+v", acts)
	}
}

// Regression test for H2: BootTimeout spans Booting+Enrolling combined and emits ActIsolate on timeout.
func TestBootTimeoutCombinedAcrossBootingAndEnrolling(t *testing.T) {
	f := NewFleet(testPolicy(), "v1", "a")
	at := t0
	f.Step(Event{Kind: EvTick, At: at})
	f.Step(Event{Kind: EvPowerCycled, Node: "a", At: at})

	// Enroll at 4m (inside 5m BootTimeout).
	f.Step(Event{Kind: EvEnrolled, Node: "a", At: at.Add(4 * time.Minute)})
	if f.Nodes["a"].State != Enrolling {
		t.Fatalf("expected Enrolling, got %s", f.Nodes["a"].State)
	}

	// At 5m30s total (only 1m30s in Enrolling), combined BootTimeout of 5m has expired.
	acts := f.Step(Event{Kind: EvTick, At: at.Add(5*time.Minute + 30*time.Second)})
	if f.Nodes["a"].BootFailures != 1 {
		t.Fatalf("expected combined BootTimeout failure, got BootFailures=%d", f.Nodes["a"].BootFailures)
	}
	if !has(acts, ActIsolate, "a") {
		t.Fatalf("timeout in Enrolling must emit ActIsolate to revoke cert: %+v", acts)
	}
}

func TestBootFailuresHold(t *testing.T) {
	f := NewFleet(testPolicy(), "v1", "a")
	at := t0
	f.Step(Event{Kind: EvTick, At: at})
	for i := 0; i < 3; i++ {
		f.Step(Event{Kind: EvPowerCycled, Node: "a", At: at})
		at = at.Add(6 * time.Minute)
		f.Step(Event{Kind: EvTick, At: at})
	}
	if f.Nodes["a"].State != Held {
		t.Fatalf("expected Held after 3 boot timeouts, got %s", f.Nodes["a"].State)
	}
}

// Regression test for M1: Reconcile re-asserts PowerOff for Held, syncs Maintenance, and enforces HardMaxAge.
func TestReconcileHandlesHeldMaintenanceAndOverAge(t *testing.T) {
	f, at := upFleet(t, testPolicy())
	f.Nodes["a"].State = Held
	f.Nodes["b"].State = Booting

	acts := f.Reconcile(at)
	if !has(acts, ActIsolate, "a") || !has(acts, ActPowerOff, "a") {
		t.Fatalf("Held node a must receive ActIsolate and ActPowerOff on Reconcile: %+v", acts)
	}
	if !has(acts, ActIsolate, "b") || !has(acts, ActPowerCycle, "b") {
		t.Fatalf("in-flight node b should restart from Isolated: %+v", acts)
	}
	if !has(acts, ActMaintenance, "") {
		t.Fatalf("Reconcile must unconditionally sync ActMaintenance: %+v", acts)
	}

	// Downtime exceeding HardMaxAge must isolate Healthy nodes immediately on Reconcile.
	f2, at2 := upFleet(t, testPolicy())
	acts2 := f2.Reconcile(at2.Add(9 * time.Hour))
	for _, id := range []NodeID{"a", "b"} {
		if !has(acts2, ActIsolate, id) {
			t.Fatalf("over-age node %s must be isolated on Reconcile: %+v", id, acts2)
		}
	}
}

// Regression test for M2: repeated short-lived EvHealthFail holds node instead of infinite power-cycling,
// and trigger during Draining within ReinfectWindow counts as reinfection.
func TestShortLivedHealthFailLoopHolds(t *testing.T) {
	p := testPolicy()
	f := NewFleet(p, "v1", "a")
	at := settle(f, f.Step(Event{Kind: EvTick, At: t0}), t0)

	var acts []Action
	for i := 0; i < 3; i++ {
		at = at.Add(30 * time.Second) // fails within HealthFailWindow (5m)
		acts = f.Step(Event{Kind: EvHealthFail, Node: "a", At: at})
		if i < 2 {
			at = settle(f, acts, at)
		}
	}
	if f.Nodes["a"].State != Held || !has(acts, ActPowerOff, "a") {
		t.Fatalf("crash-looping node should be Held after 3 short-lived health failures, got %s", f.Nodes["a"].State)
	}
}

func TestDrainingTriggerWithinReinfectWindowCounts(t *testing.T) {
	p := testPolicy()
	f, at := upFleet(t, p)
	f.Nodes["a"].State = Draining
	f.Nodes["a"].Since = at.Add(time.Minute)

	trigger(f, "a", at.Add(2*time.Minute))
	if f.Reinfections["v1"] != 1 {
		t.Fatalf("trigger on Draining node within ReinfectWindow must count as reinfection, got %d", f.Reinfections["v1"])
	}
}
