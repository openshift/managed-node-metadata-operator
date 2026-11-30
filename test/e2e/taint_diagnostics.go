package osde2etests

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// taintTestKey is the taint key the "taints are synced" table synchronises, and the
	// only key whose value and effect may be named in diagnostics.
	taintTestKey = "osde2e"

	// maxTaintFieldLen bounds how much of a taint value or effect is rendered into the
	// failure summary, so diagnostics stay small regardless of node state.
	maxTaintFieldLen = 32
)

// haveTaint reports whether the node carries the taint the table entry asked for. An
// empty taintMap means the entry expects the node to carry no taints at all.
//
// This is the suite's success criterion for the taint table. It lives here, untagged and
// at package level, so the specs exercise the same function the suite does: taintProbe
// describes whichever taint this function judged, and the two must not drift apart.
func haveTaint(node corev1.Node, taintMap map[string]string) bool {
	nodeTaints := node.Spec.Taints
	if len(taintMap) == 0 {
		return len(nodeTaints) == 0
	}
	for _, taint := range nodeTaints {
		if taint.Key == taintMap["key"] {
			return taint.Value == taintMap["value"] && string(taint.Effect) == taintMap["effect"]
		}
	}
	return false
}

// taintSighting is a bounded record of one node observation. It deliberately holds
// nothing but the state of the test taint plus a count of the taints that belong to
// someone else, so no node identity or unrelated metadata can reach test output.
type taintSighting struct {
	present       bool
	value         string
	effect        string
	valueMatched  bool
	effectMatched bool
	occurrences   int
	otherTaints   int
}

// taintProbe retains what the taint poll actually saw.
//
// wait.For polls through apimachinery's PollUntilContextCancel, which stops at the first
// error the condition returns. A mismatch is reported as (false, nil) and is forgotten,
// so when a late List or Get call fails - for example when the client rate limiter trips
// the poll deadline - the only thing left in the JUnit failure is that terminal error,
// and every earlier observation is lost. The probe keeps a bounded summary of those
// observations so a failure can be told apart from a read error.
//
// The probe observes; it never issues a request, changes the success criteria, or
// affects how long the existing poll runs.
type taintProbe struct {
	// key is the taint key whose state may be described in diagnostics.
	key string
	// expected is the taint the table entry asked for; empty means "expect no taints".
	expected map[string]string

	attempts  int
	nodeReads int
	// mismatches counts node evaluations that did not meet the success criterion.
	mismatches int
	// errored records whether the poll stopped because a List or Get call failed.
	errored bool
	// deadlineExpired records whether the poll deadline had already passed when that
	// happened, which makes the read error a symptom rather than a cause.
	deadlineExpired bool
	last            *taintSighting
}

// newTaintProbe returns a probe for the taint a "taints are synced" entry expects.
// An empty expectation means the entry expects the node to carry no taints at all.
func newTaintProbe(expected map[string]string) *taintProbe {
	key := expected["key"]
	if key == "" {
		// The entry that expects every taint to be removed carries no key of its own.
		key = taintTestKey
	}
	return &taintProbe{key: key, expected: expected}
}

// poll wraps the existing wait condition to count attempts and to record how the poll
// ended. It forwards the condition's result untouched.
func (p *taintProbe) poll(condition func(context.Context) (bool, error)) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		p.attempts++
		matched, err := condition(ctx)
		p.errored = err != nil
		p.deadlineExpired = ctx.Err() != nil
		return matched, err
	}
}

// observe wraps the node matcher so a mismatch is retained instead of being collapsed
// into a bare false. It returns exactly what the wrapped matcher returned.
func (p *taintProbe) observe(have func(corev1.Node, map[string]string) bool) func(corev1.Node, map[string]string) bool {
	return func(node corev1.Node, taintMap map[string]string) bool {
		p.nodeReads++
		matched := have(node, taintMap)
		if !matched {
			p.mismatches++
			p.last = p.sight(node)
		}
		return matched
	}
}

// sight reduces a node to the bounded state of the test taint alone.
func (p *taintProbe) sight(node corev1.Node) *taintSighting {
	sighting := &taintSighting{}
	for _, taint := range node.Spec.Taints {
		if taint.Key != p.key {
			sighting.otherTaints++
			continue
		}
		sighting.occurrences++
		if sighting.present {
			// Taints are unique by key and effect, so the same key can appear more than
			// once. haveTaint judges the first one, so that is the one to describe.
			continue
		}
		sighting.present = true
		sighting.value = taint.Value
		sighting.effect = string(taint.Effect)
	}
	sighting.valueMatched = sighting.present && sighting.value == p.expected["value"]
	sighting.effectMatched = sighting.present && sighting.effect == p.expected["effect"]
	return sighting
}

// String renders the failure summary. Gomega only formats an assertion description when
// the assertion fails, so this runs on the failure path only.
func (p *taintProbe) String() string {
	var b strings.Builder

	fmt.Fprintf(&b, "taint sync diagnostics: poll attempts: %d, nodes evaluated: %d, mismatches observed: %d\n",
		p.attempts, p.nodeReads, p.mismatches)
	fmt.Fprintf(&b, "  outcome: %s\n", p.outcome())
	fmt.Fprintf(&b, "  expected: %s\n", p.expectation())

	switch {
	case p.last != nil:
		fmt.Fprintf(&b, "  last observed mismatch: %s\n", p.last.describe(p.expectsTaint()))
		if p.mismatches > 1 {
			b.WriteString("  note: node identity is redacted, so successive mismatches may describe different nodes\n")
		}
	case p.nodeReads == 0:
		b.WriteString("  last observed mismatch: none - no node's taint state was read, so none was ever observed\n")
	case p.errored:
		// Some nodes matched and then a read failed, which ended the poll before the
		// rest were reached. Saying only that nothing mismatched would read as if every
		// node had been checked and had converged.
		b.WriteString("  last observed mismatch: none - the nodes evaluated before the failed read met the expected taint state; any remaining node was never evaluated\n")
	default:
		b.WriteString("  last observed mismatch: none - every node evaluated met the expected taint state\n")
	}

	return strings.TrimRight(b.String(), "\n")
}

// outcome says how the poll ended, so a read that broke is not confused with a poll that
// simply ran out of time.
func (p *taintProbe) outcome() string {
	switch {
	case p.attempts == 0:
		return "no poll attempt completed"
	case p.errored && p.deadlineExpired:
		return fmt.Sprintf("the poll deadline expired during attempt %d; the error above is a symptom of that deadline, not an independent failure", p.attempts)
	case p.errored:
		return fmt.Sprintf("polling stopped on attempt %d because a machine List or node Get call failed before the deadline (see the error above)", p.attempts)
	default:
		return "polling ran to its deadline without a machine List or node Get failure"
	}
}

// expectsTaint reports whether the entry expects the test taint to be present.
func (p *taintProbe) expectsTaint() bool {
	return len(p.expected) > 0
}

// expectation describes the synthetic taint the table entry asked for. Those values come
// from the test table itself, but they are bounded like every other rendered field so the
// summary stays a fixed size whatever a future entry puts in the table.
func (p *taintProbe) expectation() string {
	if !p.expectsTaint() {
		return fmt.Sprintf("no taints at all on the node (test taint key %s)", boundedTaintField(p.key))
	}
	return fmt.Sprintf("taint key %s with value %s and effect %s",
		boundedTaintField(p.key),
		boundedTaintField(p.expected["value"]),
		boundedTaintField(p.expected["effect"]))
}

// describe renders the sighting. Only the test taint's own value and effect are shown,
// bounded in length; every other taint is reduced to a count.
func (s *taintSighting) describe(expectsTaint bool) string {
	parts := make([]string, 0, 5)

	if s.present {
		parts = append(parts,
			"test taint present",
			fmt.Sprintf("value %s (%s)", boundedTaintField(s.value), matchWord(s.valueMatched, expectsTaint)),
			fmt.Sprintf("effect %s (%s)", boundedTaintField(s.effect), matchWord(s.effectMatched, expectsTaint)))
		if s.occurrences > 1 {
			parts = append(parts, fmt.Sprintf("taints sharing the test taint key: %d", s.occurrences))
		}
	} else {
		parts = append(parts, "test taint absent")
	}

	parts = append(parts, fmt.Sprintf("other taints present: %d (keys and values redacted)", s.otherTaints))

	return strings.Join(parts, ", ")
}

// matchWord describes a field comparison, or says the comparison does not apply when the
// entry expects the taint to be gone entirely.
func matchWord(matched, expectsTaint bool) string {
	if !expectsTaint {
		return "no value expected"
	}
	if matched {
		return "matches"
	}
	return "does not match"
}

// boundedTaintField quotes and length-bounds a taint field for test output. Quoting also
// escapes any control character, so a taint value cannot forge extra output lines.
func boundedTaintField(value string) string {
	if len(value) > maxTaintFieldLen {
		return strconv.Quote(value[:maxTaintFieldLen]) + " (truncated)"
	}
	return strconv.Quote(value)
}
