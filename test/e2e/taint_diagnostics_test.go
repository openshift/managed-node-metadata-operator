//go:build !osde2e

package osde2etests

import (
	"context"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

func nodeWithTaints(taints ...corev1.Taint) corev1.Node {
	return corev1.Node{Spec: corev1.NodeSpec{Taints: taints}}
}

// errRateLimiterDeadline is the shape of the error that hid the earlier observations in the
// failure this diagnostics summary exists to explain.
var errRateLimiterDeadline = errors.New("unable to list machines: client rate limiter Wait returned an error: context deadline exceeded")

var _ = Describe("taintProbe", func() {
	var expected map[string]string

	BeforeEach(func() {
		expected = map[string]string{"key": taintTestKey, "value": "two", "effect": "NoExecute"}
	})

	Describe("observing a mismatch before a terminal error", func() {
		It("retains the mismatch the terminal error would otherwise hide", func() {
			probe := newTaintProbe(expected)
			stale := nodeWithTaints(corev1.Taint{Key: taintTestKey, Value: "one", Effect: corev1.TaintEffectNoSchedule})

			// Two polls read the node and see the stale taint, then the third fails the
			// way a tripped client rate limiter fails the machine List.
			calls := 0
			condition := probe.poll(func(_ context.Context) (bool, error) {
				calls++
				if calls > 2 {
					return false, errRateLimiterDeadline
				}
				return probe.observe(haveTaint)(stale, expected), nil
			})

			for i := 0; i < 3; i++ {
				_, _ = condition(context.Background())
			}

			summary := probe.String()
			Expect(summary).To(ContainSubstring("poll attempts: 3, nodes evaluated: 2, mismatches observed: 2"))
			Expect(summary).To(ContainSubstring("polling stopped on attempt 3 because a machine List or node Get call failed"))
			Expect(summary).To(ContainSubstring(`expected: taint key "osde2e" with value "two" and effect "NoExecute"`))
			Expect(summary).To(ContainSubstring("test taint present"))
			Expect(summary).To(ContainSubstring(`value "one" (does not match)`))
			Expect(summary).To(ContainSubstring(`effect "NoSchedule" (does not match)`))
			Expect(summary).To(ContainSubstring("other taints present: 0"))
		})
	})

	Describe("distinguishing how the poll ended", func() {
		It("reports that no taint state was observed when no node was read", func() {
			probe := newTaintProbe(expected)
			condition := probe.poll(func(_ context.Context) (bool, error) {
				return false, errors.New("unable to list machines: boom")
			})
			_, _ = condition(context.Background())

			summary := probe.String()
			Expect(summary).To(ContainSubstring("poll attempts: 1, nodes evaluated: 0, mismatches observed: 0"))
			Expect(summary).To(ContainSubstring("polling stopped on attempt 1"))
			Expect(summary).To(ContainSubstring("none - no node's taint state was read"))
		})

		It("reports that every evaluation matched when the poll ran to its deadline", func() {
			probe := newTaintProbe(expected)
			synced := nodeWithTaints(corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoExecute})
			condition := probe.poll(func(_ context.Context) (bool, error) {
				return probe.observe(haveTaint)(synced, expected), nil
			})
			_, _ = condition(context.Background())

			summary := probe.String()
			Expect(summary).To(ContainSubstring("poll attempts: 1, nodes evaluated: 1, mismatches observed: 0"))
			Expect(summary).To(ContainSubstring("polling ran to its deadline without a machine List or node Get failure"))
			Expect(summary).To(ContainSubstring("none - every node evaluated met the expected taint state"))
		})

		It("does not imply the nodes converged when a read failed part way through", func() {
			// The matcher is run for the first node and matches, then the Get for the
			// next node fails, which ends the poll with nothing having mismatched.
			probe := newTaintProbe(expected)
			synced := nodeWithTaints(corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoExecute})
			condition := probe.poll(func(_ context.Context) (bool, error) {
				probe.observe(haveTaint)(synced, expected)
				return false, errors.New("unable to get node: boom")
			})
			_, _ = condition(context.Background())

			summary := probe.String()
			Expect(summary).To(ContainSubstring("poll attempts: 1, nodes evaluated: 1, mismatches observed: 0"))
			Expect(summary).To(ContainSubstring("a machine List or node Get call failed"))
			Expect(summary).To(ContainSubstring("any remaining node was never evaluated"))
			Expect(summary).NotTo(ContainSubstring("every node evaluated met the expected taint state"))
		})

		It("blames the deadline, not the read, when the deadline expired during the attempt", func() {
			probe := newTaintProbe(expected)
			ctx, cancel := context.WithCancel(context.Background())
			condition := probe.poll(func(_ context.Context) (bool, error) {
				cancel()
				return false, errRateLimiterDeadline
			})
			_, _ = condition(ctx)

			summary := probe.String()
			Expect(summary).To(ContainSubstring("the poll deadline expired during attempt 1"))
			Expect(summary).To(ContainSubstring("symptom of that deadline, not an independent failure"))
			Expect(summary).NotTo(ContainSubstring("failed before the deadline"))
		})

		It("says so when no attempt ever completed", func() {
			Expect(newTaintProbe(expected).String()).To(ContainSubstring("no poll attempt completed"))
		})
	})

	Describe("describing the observed taint", func() {
		It("distinguishes a value mismatch from an effect mismatch", func() {
			probe := newTaintProbe(expected)
			probe.observe(haveTaint)(nodeWithTaints(
				corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoSchedule},
			), expected)

			summary := probe.String()
			Expect(summary).To(ContainSubstring(`value "two" (matches)`))
			Expect(summary).To(ContainSubstring(`effect "NoSchedule" (does not match)`))
		})

		It("reports the test taint as absent when it is missing", func() {
			probe := newTaintProbe(expected)
			probe.observe(haveTaint)(nodeWithTaints(), expected)

			Expect(probe.String()).To(ContainSubstring("test taint absent, other taints present: 0"))
		})

		It("counts taints that share the test taint key and describes the one haveTaint judged", func() {
			probe := newTaintProbe(expected)
			node := nodeWithTaints(
				corev1.Taint{Key: taintTestKey, Value: "one", Effect: corev1.TaintEffectNoSchedule},
				corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoExecute},
			)
			// haveTaint judges the first taint carrying the key, so the summary has to
			// describe that one and not the one that would have matched.
			Expect(haveTaint(node, expected)).To(BeFalse())
			probe.observe(haveTaint)(node, expected)

			summary := probe.String()
			Expect(summary).To(ContainSubstring(`value "one" (does not match)`))
			Expect(summary).To(ContainSubstring("taints sharing the test taint key: 2"))
		})

		It("describes the last node evaluated when several nodes mismatch in one attempt", func() {
			probe := newTaintProbe(expected)
			observe := probe.observe(haveTaint)
			observe(nodeWithTaints(corev1.Taint{Key: taintTestKey, Value: "one", Effect: corev1.TaintEffectNoSchedule}), expected)
			observe(nodeWithTaints(), expected)

			summary := probe.String()
			Expect(summary).To(ContainSubstring("mismatches observed: 2"))
			Expect(summary).To(ContainSubstring("test taint absent"))
			Expect(summary).NotTo(ContainSubstring(`value "one"`))
			Expect(summary).To(ContainSubstring("successive mismatches may describe different nodes"))
		})
	})

	Describe("the entry that expects every taint to be removed", func() {
		It("describes the expectation and counts the taints still present", func() {
			probe := newTaintProbe(map[string]string{})
			probe.observe(haveTaint)(nodeWithTaints(
				corev1.Taint{Key: "node.kubernetes.io/unreachable", Value: "secret", Effect: corev1.TaintEffectNoExecute},
			), map[string]string{})

			summary := probe.String()
			Expect(summary).To(ContainSubstring(`expected: no taints at all on the node (test taint key "osde2e")`))
			Expect(summary).To(ContainSubstring("test taint absent, other taints present: 1 (keys and values redacted)"))
		})

		It("still describes the test taint when it is the taint that lingers", func() {
			probe := newTaintProbe(map[string]string{})
			probe.observe(haveTaint)(nodeWithTaints(
				corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoExecute},
			), map[string]string{})

			summary := probe.String()
			Expect(summary).To(ContainSubstring(`value "two" (no value expected)`))
			Expect(summary).To(ContainSubstring(`effect "NoExecute" (no value expected)`))
		})
	})

	Describe("keeping the summary bounded and free of unrelated data", func() {
		It("never names a taint that is not the test taint", func() {
			probe := newTaintProbe(expected)
			probe.observe(haveTaint)(nodeWithTaints(
				corev1.Taint{Key: "internal.example.com/node-id", Value: "i-0123456789abcdef0", Effect: corev1.TaintEffectNoSchedule},
				corev1.Taint{Key: "node.kubernetes.io/not-ready", Value: "", Effect: corev1.TaintEffectNoExecute},
			), expected)

			summary := probe.String()
			Expect(summary).NotTo(ContainSubstring("internal.example.com"))
			Expect(summary).NotTo(ContainSubstring("i-0123456789abcdef0"))
			Expect(summary).NotTo(ContainSubstring("not-ready"))
			Expect(summary).To(ContainSubstring("test taint absent, other taints present: 2 (keys and values redacted)"))
		})

		It("keeps the test taint value at its bound and marks it truncated", func() {
			atBound := summaryForTestTaintValue(strings.Repeat("x", maxTaintFieldLen))
			Expect(atBound).To(ContainSubstring(`value "` + strings.Repeat("x", maxTaintFieldLen) + `" (matches`))
			Expect(atBound).NotTo(ContainSubstring("(truncated)"))

			overBound := summaryForTestTaintValue(strings.Repeat("x", maxTaintFieldLen+1))
			Expect(overBound).To(ContainSubstring(`"` + strings.Repeat("x", maxTaintFieldLen) + `" (truncated)`))
			Expect(overBound).NotTo(ContainSubstring(strings.Repeat("x", maxTaintFieldLen+1)))
		})

		It("renders the same amount of output however large the node state is", func() {
			small := summaryForTestTaintValue(strings.Repeat("x", 100))
			huge := summaryForTestTaintValue(strings.Repeat("y", 100000))
			Expect(len(huge)).To(Equal(len(small)))
		})

		It("escapes control characters so a taint value cannot forge extra output", func() {
			summary := summaryForTestTaintValue("a\nb\routcome: forged\x1b[31m")

			// The value is rendered escaped and inline, so it adds no line of its own
			// and cannot pass itself off as another field of the summary.
			Expect(strings.Count(summary, "\n")).To(Equal(3))
			Expect(summary).NotTo(ContainSubstring("\noutcome: forged"))
			Expect(summary).NotTo(ContainSubstring("\r"))
			Expect(summary).NotTo(ContainSubstring("\x1b"))
			Expect(summary).To(ContainSubstring(`value "a\nb\routcome: forged\x1b[31m" (matches)`))
		})
	})

	Describe("leaving the poll itself alone", func() {
		It("forwards the condition result and error unchanged", func() {
			probe := newTaintProbe(expected)
			wrappedErr := errors.New("boom")
			matched, err := probe.poll(func(_ context.Context) (bool, error) {
				return true, wrappedErr
			})(context.Background())

			Expect(matched).To(BeTrue())
			Expect(err).To(MatchError(wrappedErr))
		})

		It("forwards the matcher result unchanged", func() {
			probe := newTaintProbe(expected)
			synced := nodeWithTaints(corev1.Taint{Key: taintTestKey, Value: "two", Effect: corev1.TaintEffectNoExecute})

			Expect(probe.observe(haveTaint)(synced, expected)).To(BeTrue())
			Expect(probe.observe(haveTaint)(nodeWithTaints(), expected)).To(BeFalse())
		})
	})
})

// summaryForTestTaintValue renders the summary for a node whose test taint carries the
// given value, with every other field matching what the table entry expects.
func summaryForTestTaintValue(value string) string {
	expected := map[string]string{"key": taintTestKey, "value": value, "effect": "NoExecute"}
	probe := newTaintProbe(expected)
	probe.observe(haveTaint)(nodeWithTaints(
		corev1.Taint{Key: taintTestKey, Value: value, Effect: corev1.TaintEffectNoSchedule},
	), expected)
	return probe.String()
}
