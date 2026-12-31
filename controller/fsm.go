// Package fsm is the decision core of the out-of-band remediation controller.
//
// It is deliberately pure and uses only the Go standard library: Step maps
// (fleet state, event) to (new state, actions) and performs no I/O, reads no
// clock, and uses no randomness. An executor persists the new state *before*
// running the actions, and every action is idempotent, so a crash at any point
// is recovered by replaying actions or calling Reconcile.
//
// Invariant: a node is in the gateway deny set (no egress, no backend) unless
// it is Healthy or Draining. Only ActAdmit lifts it; ActIsolate re-asserts it.
// Boot windows (F5/F6) are only opened after power-off is confirmed (EvPowerCycled).
package fsm

import (
	"fmt"
	"hash/fnv"
	"sort"
	"time"
)

type (
	NodeID  string
	ImageID string
)

// State is the lifecycle state of one front node.
type State int

const (
	Off          State = iota // never booted by this controller
	PowerCycling              // smart-plug off/wait/on in progress; F5/F6 still closed until plug-off confirmed
	Booting                   // power-cycled confirmed; PXE/HTTP-boot + one-time enrollment window open
	Enrolling                 // enrolled (short-lived cert issued); awaiting health checks
	Healthy                   // admitted: in ingress pool, may reach the backend shim
	Draining                  // scheduled rotation: no new connections, finishing in-flight
	Isolated                  // contained: out of pool, in deny set, cert denied; waits for a boot slot
	Held                      // powered off; waits for a human
)

func (s State) String() string {
	names := [...]string{"Off", "PowerCycling", "Booting", "Enrolling", "Healthy", "Draining", "Isolated", "Held"}
	if int(s) < 0 || int(s) >= len(names) {
		return fmt.Sprintf("State(%d)", s)
	}
	return names[s]
}

// Mode is fleet-wide.
type Mode int

const (
	Normal   Mode = iota
	Lockdown      // fleet-wide incident: contain everything, boot nothing, page a human
)

type EventKind int

const (
	EvTick            EventKind = iota // periodic: timeouts, rotation, dwell ceiling
	EvTrigger                          // security signal about a node
	EvPowerCycled                      // executor confirmed plug off -> discharge -> mint token -> open F5/F6 -> plug on
	EvPowerCycleFail                   // executor failed to power-cycle the node (e.g. smart plug unreachable)
	EvEnrolled                         // node redeemed its one-time boot token
	EvHealthOK                         // external health check passed
	EvHealthFail                       // external health check failed (availability, not security)
	EvDrained                          // ingress reports no in-flight connections
	EvPublishImage                     // operator publishes a new signed boot image
	EvOperatorRelease                  // human: release a Held node, or end Lockdown if Node == ""
)

// Source says where a trigger came from, which decides how far it is trusted.
type Source int

const (
	SrcInNode  Source = iota // Tetragon/canary on the node: advisory, can be suppressed
	SrcGateway               // denied egress / segmentation violation seen off-box
	SrcShim                  // backend shim: quota exceeded, authz failure spike
)

func (s Source) String() string {
	names := [...]string{"in-node", "gateway", "shim"}
	if int(s) < 0 || int(s) >= len(names) {
		return fmt.Sprintf("Source(%d)", s)
	}
	return names[s]
}

type Event struct {
	Kind     EventKind
	Node     NodeID
	Image    ImageID // EvPublishImage
	Source   Source
	Reporter NodeID // SrcInNode only: node that sent the alert, derived from its source address
	At       time.Time
}

type ActionKind int

const (
	ActIsolate     ActionKind = iota // gateway deny set (all chains) + close F5/F6, shim allow-map clear, HAProxy remove + shutdown sessions
	ActAdmit                         // shim allow-map update (active cert serial), lift deny set, add to pool
	ActDrain                         // ingress: stop sending new connections
	ActPowerCycle                    // executor order: plug off (confirm) -> wait discharge -> mint token & open F5/F6 -> plug on -> EvPowerCycled
	ActPowerOff                      // hard power off via smart plug
	ActMaintenance                   // ingress: serve static maintenance page (On) or stop (!On)
	ActAlert                         // page a human
)

type Action struct {
	Kind   ActionKind
	Node   NodeID
	Image  ImageID // ActPowerCycle
	On     bool    // ActMaintenance
	Reason string  // ActAlert
}

type Policy struct {
	MinHealthy         int           // floor for *voluntary* disruption (rotation)
	MaxConcurrentBoots int           // caps boot storms against the boot server
	MaxAge             time.Duration // rotation target (jittered down by up to 10%)
	HardMaxAge         time.Duration // dwell ceiling: isolate/rotate even below MinHealthy or during concurrent boots
	BootTimeout        time.Duration // combined Booting+Enrolling budget (and PowerCycling timeout)
	DrainTimeout       time.Duration
	RetryBackoff       time.Duration // cooldown after EvPowerCycleFail before retrying (defaults to 1m)
	HealthFailWindow   time.Duration // EvHealthFail within this duration of admission counts toward crash-loop hold (defaults to 5m)
	MaxBootFailures    int
	ReinfectWindow     time.Duration // a trigger this soon after admission counts as reinfection
	ReinfectLimit      int           // reinfections on one image before the image is tainted
	AutoRollback       bool          // if false (default), tainting CurrentImage enters Lockdown instead of downgrading to PrevImage
	MassTriggerCount   int           // distinct nodes triggering within MassTriggerWindow => Lockdown
	MassTriggerWindow  time.Duration
}

type Node struct {
	ID                     NodeID
	State                  State
	Image                  ImageID   // image this node was last booted with
	Since                  time.Time // when current State was entered
	BootStartedAt          time.Time // when Booting began (after EvPowerCycled); persists into Enrolling
	AdmittedAt             time.Time
	RotateAt               time.Time // zero value = due now
	RetryAt                time.Time // earliest time to retry PowerCycle after failure
	BootFailures           int
	ConsecutiveHealthFails int
}

type Trigger struct {
	Node NodeID
	At   time.Time
}

// Fleet is the whole controller state. All fields are exported so it can be
// persisted as JSON before actions are executed.
type Fleet struct {
	Policy       Policy
	Mode         Mode
	Nodes        map[NodeID]*Node
	CurrentImage ImageID
	PrevImage    ImageID // rollback target when Policy.AutoRollback is true
	Tainted      map[ImageID]bool
	Reinfections map[ImageID]int
	Triggers     []Trigger // recent, for mass-trigger detection
	Degraded     bool      // healthy < MinHealthy (edge-triggered alert)
	Maintenance  bool      // ingress is serving the maintenance page
}

func NewFleet(p Policy, img ImageID, ids ...NodeID) *Fleet {
	f := &Fleet{
		Policy:       p,
		CurrentImage: img,
		Nodes:        map[NodeID]*Node{},
		Tainted:      map[ImageID]bool{},
		Reinfections: map[ImageID]int{},
		// Cold start: nothing is healthy, so ingress starts on the maintenance page.
		Degraded:    true,
		Maintenance: true,
	}
	for _, id := range ids {
		f.Nodes[id] = &Node{ID: id, State: Off}
	}
	return f
}

// Step applies one event and returns the actions the executor must run.
func (f *Fleet) Step(ev Event) []Action {
	var acts []Action
	n := f.Nodes[ev.Node]
	switch ev.Kind {
	case EvTick:
		acts = f.onTick(ev.At)
	case EvTrigger:
		acts = f.onTrigger(ev)
	case EvPowerCycled:
		acts = f.onPowerCycled(n, ev.At)
	case EvPowerCycleFail:
		acts = f.onPowerCycleFail(n, ev.At)
	case EvEnrolled:
		if n != nil && n.State == Booting {
			// Preserve n.BootStartedAt so BootTimeout covers Booting+Enrolling combined.
			f.set(n, Enrolling, ev.At)
		}
	case EvHealthOK:
		if n != nil && n.State == Enrolling {
			acts = f.admit(n, ev.At)
		}
	case EvHealthFail:
		acts = f.onHealthFail(n, ev.At)
	case EvDrained:
		if n != nil && n.State == Draining {
			n.ConsecutiveHealthFails = 0
			acts = f.isolate(n, ev.At)
		}
	case EvPublishImage:
		acts = f.onPublishImage(ev.Image)
	case EvOperatorRelease:
		acts = f.release(ev)
	}
	acts = append(acts, f.scheduleBoots(ev.At)...)
	return append(acts, f.checkCapacity()...)
}

// Reconcile is called once after the controller restarts from persisted state.
// Alerts may have been missed while it was down, so everything is suspect:
// in-flight transitions restart from Isolated, Held nodes re-assert PowerOff,
// over-age Healthy nodes are isolated immediately, remaining Healthy nodes are
// due for rotation, and Maintenance state is unconditionally re-synced.
func (f *Fleet) Reconcile(at time.Time) []Action {
	var acts []Action
	for _, n := range f.sorted() {
		switch n.State {
		case PowerCycling, Booting, Enrolling, Draining:
			n.RetryAt = time.Time{}
			acts = append(acts, f.isolate(n, at)...)
		case Healthy:
			if !n.AdmittedAt.IsZero() && at.Sub(n.AdmittedAt) >= f.Policy.HardMaxAge {
				acts = append(acts, f.isolate(n, at)...)
				acts = append(acts, alert(n.ID, "hard max age reached during downtime: forcing isolation"))
			} else {
				n.RotateAt = time.Time{}
			}
		case Held:
			acts = append(acts,
				Action{Kind: ActIsolate, Node: n.ID},
				Action{Kind: ActPowerOff, Node: n.ID},
			)
		default:
			acts = append(acts, Action{Kind: ActIsolate, Node: n.ID})
		}
	}
	acts = append(acts, f.scheduleBoots(at)...)
	// Sync degraded alert via checkCapacity, and always emit ActMaintenance on restart
	// so ingress matches controller state even if f.Maintenance did not flip.
	m := f.count(Healthy) == 0
	f.Maintenance = m
	acts = append(acts, f.checkCapacity()...)
	acts = append(acts, Action{Kind: ActMaintenance, On: m})
	return acts
}

func (f *Fleet) onPublishImage(img ImageID) []Action {
	if img == "" || img == f.CurrentImage || f.Tainted[img] {
		return nil
	}
	if f.Policy.AutoRollback && !f.Tainted[f.CurrentImage] {
		f.PrevImage = f.CurrentImage
	} else {
		f.PrevImage = ""
	}
	f.CurrentImage = img
	f.markStale()
	return nil
}

func (f *Fleet) onPowerCycled(n *Node, at time.Time) []Action {
	if n == nil {
		return nil
	}
	switch n.State {
	case PowerCycling:
		if f.Mode == Lockdown || f.Tainted[n.Image] || n.Image != f.CurrentImage {
			return f.isolate(n, at)
		}
		f.set(n, Booting, at)
		n.BootStartedAt = at
		return nil
	case Held:
		// Plug-on raced with a transition to Held (e.g. Lockdown); power it back off.
		return []Action{
			{Kind: ActIsolate, Node: n.ID},
			{Kind: ActPowerOff, Node: n.ID},
		}
	default:
		return nil
	}
}

func (f *Fleet) onPowerCycleFail(n *Node, at time.Time) []Action {
	if n == nil || n.State != PowerCycling {
		return nil
	}
	n.BootFailures++
	acts := f.isolate(n, at)
	acts = append(acts, alert(n.ID, "power cycle failed (%d/%d)", n.BootFailures, f.Policy.MaxBootFailures))
	if f.Policy.MaxBootFailures > 0 && n.BootFailures >= f.Policy.MaxBootFailures {
		f.set(n, Held, at)
		acts = append(acts,
			Action{Kind: ActPowerOff, Node: n.ID},
			alert(n.ID, "held after %d failed boots", n.BootFailures),
		)
		return acts
	}
	n.RetryAt = at.Add(f.retryBackoff())
	return acts
}

func (f *Fleet) onHealthFail(n *Node, at time.Time) []Action {
	// Not a security event (no reinfection/mass counting), but an
	// unhealthy untrusted node is still contained before it is rebooted.
	if n == nil || n.State != Healthy {
		return nil
	}
	acts := f.isolate(n, at)
	if !n.AdmittedAt.IsZero() && at.Sub(n.AdmittedAt) < f.healthFailWindow() {
		n.ConsecutiveHealthFails++
		acts = append(acts, alert(n.ID, "short-lived health failure (%d/%d)", n.ConsecutiveHealthFails, f.Policy.MaxBootFailures))
		if f.Policy.MaxBootFailures > 0 && n.ConsecutiveHealthFails >= f.Policy.MaxBootFailures {
			f.set(n, Held, at)
			acts = append(acts,
				Action{Kind: ActPowerOff, Node: n.ID},
				alert(n.ID, "held after %d short-lived health failures", n.ConsecutiveHealthFails),
			)
		}
		return acts
	}
	n.ConsecutiveHealthFails = 0
	return append(acts, alert(n.ID, "isolated: health check failed"))
}

func (f *Fleet) onTrigger(ev Event) []Action {
	var acts []Action
	target := ev.Node
	// In-node alerts come from an untrusted host. A node may only report on
	// itself; reporting on a peer is itself treated as a compromise signal.
	// Worst case, a compromised node can get *itself* isolated.
	if ev.Source == SrcInNode && ev.Reporter != ev.Node {
		target = ev.Reporter
		acts = append(acts, alert(target, "cross-node report about %s", ev.Node))
	}
	n := f.Nodes[target]
	if n == nil {
		return append(acts, alert(target, "trigger for unknown node"))
	}
	switch n.State {
	case Off, Isolated, PowerCycling, Held:
		return acts // already contained or waiting for confirmed power-off
	case Booting, Enrolling:
		// Drop buffered triggers that occurred before the latest power-cycle completed.
		if !n.BootStartedAt.IsZero() && ev.At.Before(n.BootStartedAt) {
			return acts
		}
	}
	// A trigger before admission, or shortly after it, means a freshly
	// rebuilt node was compromised again: rebuilding is not helping.
	reinfected := n.State == Booting || n.State == Enrolling ||
		((n.State == Healthy || n.State == Draining) && ev.At.Sub(n.AdmittedAt) < f.Policy.ReinfectWindow)

	// Never gated by the disruption budget: once a node trips a sensor it
	// loses egress and backend access, even if that leaves zero healthy nodes.
	acts = append(acts, f.isolate(n, ev.At)...)
	acts = append(acts, alert(n.ID, "isolated: trigger from %s", ev.Source))
	if reinfected {
		acts = append(acts, f.recordReinfection(n, ev.At)...)
	}
	return append(acts, f.recordTrigger(n.ID, ev.At)...)
}

func (f *Fleet) onTick(at time.Time) []Action {
	var acts []Action
	p := f.Policy
	for _, n := range f.sorted() {
		switch n.State {
		case PowerCycling:
			if at.Sub(n.Since) < p.BootTimeout {
				continue
			}
			acts = append(acts, f.failBoot(n, at)...)
		case Booting, Enrolling:
			started := n.BootStartedAt
			if started.IsZero() {
				started = n.Since
			}
			if at.Sub(started) < p.BootTimeout {
				continue
			}
			acts = append(acts, f.failBoot(n, at)...)
		case Draining:
			if at.Sub(n.Since) >= p.DrainTimeout ||
				(!n.AdmittedAt.IsZero() && at.Sub(n.AdmittedAt) >= p.HardMaxAge) {
				n.ConsecutiveHealthFails = 0
				acts = append(acts, f.isolate(n, at)...)
			}
		case Healthy:
			if n.ConsecutiveHealthFails > 0 && !n.AdmittedAt.IsZero() && at.Sub(n.AdmittedAt) >= f.healthFailWindow() {
				n.ConsecutiveHealthFails = 0
			}
		}
	}
	return append(acts, f.rotate(at)...)
}

func (f *Fleet) failBoot(n *Node, at time.Time) []Action {
	n.BootFailures++
	// Always re-assert ActIsolate so any issued cert or open boot window is revoked.
	acts := f.isolate(n, at)
	if f.Policy.MaxBootFailures > 0 && n.BootFailures >= f.Policy.MaxBootFailures {
		f.set(n, Held, at)
		acts = append(acts,
			Action{Kind: ActPowerOff, Node: n.ID},
			alert(n.ID, "held after %d failed boots", n.BootFailures),
		)
	}
	return acts
}

func (f *Fleet) rotate(at time.Time) []Action {
	var acts []Action
	p := f.Policy

	// 1. Mandatory dwell ceiling: NEVER blocked by MinHealthy, Lockdown, or
	//    other in-flight boots/drains.
	for _, n := range f.sorted() {
		if n.State != Healthy || n.AdmittedAt.IsZero() {
			continue
		}
		age := at.Sub(n.AdmittedAt)
		if age >= p.HardMaxAge {
			acts = append(acts, f.isolate(n, at)...)
			acts = append(acts, alert(n.ID, "dwell ceiling reached: forcing isolation"))
			continue
		}
		if f.Mode == Normal && p.DrainTimeout > 0 && age >= p.HardMaxAge-p.DrainTimeout {
			healthy := f.count(Healthy)
			f.set(n, Draining, at)
			acts = append(acts, Action{Kind: ActDrain, Node: n.ID})
			if healthy-1 < p.MinHealthy {
				acts = append(acts, alert(n.ID, "dwell ceiling approaching: draining below MinHealthy"))
			}
		}
	}
	if f.Mode == Lockdown {
		return acts
	}

	// 2. Voluntary rotation: at most one voluntary disruption at a time,
	//    and never below MinHealthy.
	if f.count(Draining)+f.count(PowerCycling)+f.count(Booting)+f.count(Enrolling) > 0 {
		return acts
	}
	var due *Node
	for _, n := range f.sorted() {
		if n.State == Healthy && !at.Before(n.RotateAt) &&
			(due == nil || n.AdmittedAt.Before(due.AdmittedAt)) {
			due = n
		}
	}
	if due == nil {
		return acts
	}
	if f.count(Healthy)-1 < p.MinHealthy {
		return acts // wait for capacity; HardMaxAge forces it later
	}
	f.set(due, Draining, at)
	return append(acts, Action{Kind: ActDrain, Node: due.ID})
}

func (f *Fleet) admit(n *Node, at time.Time) []Action {
	if f.Mode == Lockdown || f.Tainted[n.Image] || n.Image != f.CurrentImage {
		return f.isolate(n, at)
	}
	f.set(n, Healthy, at)
	n.AdmittedAt, n.BootFailures = at, 0
	n.RetryAt = time.Time{}
	n.RotateAt = at.Add(f.Policy.MaxAge - jitter(n.ID, at, f.Policy.MaxAge/10))
	return []Action{{Kind: ActAdmit, Node: n.ID}}
}

func (f *Fleet) isolate(n *Node, at time.Time) []Action {
	f.set(n, Isolated, at)
	return []Action{{Kind: ActIsolate, Node: n.ID}}
}

func (f *Fleet) scheduleBoots(at time.Time) []Action {
	var acts []Action
	if f.Mode == Lockdown {
		// Don't reboot into an image that is being actively exploited. Power
		// off contained nodes (dropping any RAM-resident implant) and wait.
		for _, n := range f.sorted() {
			if n.State == Isolated {
				f.set(n, Held, at)
				acts = append(acts, Action{Kind: ActPowerOff, Node: n.ID})
			}
		}
		return acts
	}
	if f.Tainted[f.CurrentImage] {
		return nil
	}
	inFlight := f.count(PowerCycling) + f.count(Booting) + f.count(Enrolling)
	queue := f.sorted()
	sort.SliceStable(queue, func(i, j int) bool { return queue[i].Since.Before(queue[j].Since) })
	for _, n := range queue {
		if inFlight >= f.Policy.MaxConcurrentBoots {
			break
		}
		if n.State != Isolated && n.State != Off {
			continue
		}
		if !n.RetryAt.IsZero() && at.Before(n.RetryAt) {
			continue
		}
		n.Image = f.CurrentImage
		n.RetryAt = time.Time{}
		f.set(n, PowerCycling, at)
		inFlight++
		acts = append(acts, Action{Kind: ActPowerCycle, Node: n.ID, Image: n.Image})
	}
	return acts
}

func (f *Fleet) recordReinfection(n *Node, at time.Time) []Action {
	f.Reinfections[n.Image]++
	if f.Reinfections[n.Image] < f.Policy.ReinfectLimit || f.Tainted[n.Image] {
		return nil
	}
	f.Tainted[n.Image] = true
	acts := []Action{alert("", "image %s tainted after %d reinfections", n.Image, f.Reinfections[n.Image])}
	if n.Image != f.CurrentImage {
		return acts
	}
	if f.Policy.AutoRollback && f.PrevImage != "" && !f.Tainted[f.PrevImage] {
		f.CurrentImage, f.PrevImage = f.PrevImage, ""
		f.markStale()
		return append(acts, alert("", "rolled back to image %s", f.CurrentImage))
	}
	return append(acts, f.enterLockdown(at, "no untainted image to roll back to")...)
}

func (f *Fleet) recordTrigger(id NodeID, at time.Time) []Action {
	cutoff := at.Add(-f.Policy.MassTriggerWindow)
	kept := f.Triggers[:0]
	for _, t := range f.Triggers {
		if t.At.After(cutoff) {
			kept = append(kept, t)
		}
	}
	f.Triggers = append(kept, Trigger{Node: id, At: at})
	distinct := map[NodeID]bool{}
	for _, t := range f.Triggers {
		distinct[t.Node] = true
	}
	if len(distinct) >= f.Policy.MassTriggerCount {
		return f.enterLockdown(at, fmt.Sprintf("%d nodes triggered within %s", len(distinct), f.Policy.MassTriggerWindow))
	}
	return nil
}

func (f *Fleet) enterLockdown(at time.Time, reason string) []Action {
	if f.Mode == Lockdown {
		return nil
	}
	f.Mode = Lockdown
	acts := []Action{alert("", "LOCKDOWN: %s", reason)}
	// Integrity over availability: contain every active or in-flight node so
	// scheduleBoots powers them off into Held and ingress switches to maintenance.
	for _, n := range f.sorted() {
		switch n.State {
		case Healthy, Draining, PowerCycling, Booting, Enrolling:
			acts = append(acts, f.isolate(n, at)...)
		}
	}
	return acts
}

func (f *Fleet) release(ev Event) []Action {
	if ev.Node != "" {
		if n := f.Nodes[ev.Node]; n != nil && n.State == Held && f.Mode == Normal {
			n.BootFailures = 0
			n.ConsecutiveHealthFails = 0
			n.RetryAt = time.Time{}
			f.set(n, Isolated, ev.At) // requeue for boot
		}
		return nil
	}
	if f.Mode != Lockdown {
		return nil
	}
	if f.Tainted[f.CurrentImage] {
		return []Action{alert("", "refusing to end lockdown: current image %s is tainted; publish a fixed image", f.CurrentImage)}
	}
	f.Mode = Normal
	f.Triggers = nil
	for _, n := range f.sorted() {
		if n.State == Held &&
			n.BootFailures < f.Policy.MaxBootFailures &&
			n.ConsecutiveHealthFails < f.Policy.MaxBootFailures {
			n.RetryAt = time.Time{}
			f.set(n, Isolated, ev.At)
		}
	}
	return []Action{alert("", "lockdown ended by operator")}
}

func (f *Fleet) checkCapacity() []Action {
	var acts []Action
	h := f.count(Healthy)
	if d := h < f.Policy.MinHealthy; d != f.Degraded {
		f.Degraded = d
		if d {
			acts = append(acts, alert("", "degraded: %d healthy, MinHealthy %d", h, f.Policy.MinHealthy))
		}
	}
	if m := h == 0; m != f.Maintenance {
		f.Maintenance = m
		acts = append(acts, Action{Kind: ActMaintenance, On: m})
	}
	return acts
}

func (f *Fleet) markStale() {
	for _, n := range f.Nodes {
		if n.State == Healthy && n.Image != f.CurrentImage {
			n.RotateAt = time.Time{}
		}
	}
}

func (f *Fleet) retryBackoff() time.Duration {
	if f.Policy.RetryBackoff > 0 {
		return f.Policy.RetryBackoff
	}
	return time.Minute
}

func (f *Fleet) healthFailWindow() time.Duration {
	if f.Policy.HealthFailWindow > 0 {
		return f.Policy.HealthFailWindow
	}
	return 5 * time.Minute
}

func (f *Fleet) set(n *Node, s State, at time.Time) { n.State, n.Since = s, at }

func (f *Fleet) count(s State) int {
	c := 0
	for _, n := range f.Nodes {
		if n.State == s {
			c++
		}
	}
	return c
}

func (f *Fleet) sorted() []*Node {
	out := make([]*Node, 0, len(f.Nodes))
	for _, n := range f.Nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// jitter spreads rotations so nodes admitted together don't rotate together.
// Deterministic so tests are reproducible; use crypto/rand in production if
// rotation times must not be predictable.
func jitter(id NodeID, at time.Time, span time.Duration) time.Duration {
	if span <= 0 {
		return 0
	}
	h := fnv.New64a()
	fmt.Fprintf(h, "%s/%d", id, at.UnixNano())
	return time.Duration(h.Sum64() % uint64(span))
}

func alert(id NodeID, format string, a ...any) Action {
	return Action{Kind: ActAlert, Node: id, Reason: fmt.Sprintf(format, a...)}
}
