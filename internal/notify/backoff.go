package notify

import (
	"math"
	"time"
)

// Jitter bounds of Backoff (SPEC §9.4).
const (
	minJitter = 0.8
	maxJitter = 1.2
)

// Backoff returns the delay before retry attempt n (SPEC §9.4, FR-21 AC1):
//
//	min(base × 2^(n−1) × J, max)
//
// n is the attempt count after the increment; values below 1 are treated as 1.
// J = 0.8 + 0.4×rnd() is applied before the cap, so the result never exceeds max.
// rnd must return values in [0, 1) (math/rand/v2.Float64 does); results outside
// that range are clamped, and a nil rnd means no jitter (J = 1). The computation
// is done in float64, so a large n saturates at max instead of overflowing.
func Backoff(n int, base, maxDelay time.Duration, rnd func() float64) time.Duration {
	if base <= 0 || maxDelay <= 0 {
		return 0
	}
	// 2^(maxExp−1) already exceeds any time.Duration; clamping n keeps Ldexp's
	// exponent arithmetic from overflowing int for huge n.
	const maxExp = 128
	n = min(max(n, 1), maxExp)
	j := 1.0
	if rnd != nil {
		j = minJitter + (maxJitter-minJitter)*rnd()
		j = math.Min(math.Max(j, minJitter), maxJitter)
	}
	// Ldexp(base, n-1) = base × 2^(n−1); it becomes +Inf for huge n, which the
	// comparison below caps.
	d := math.Ldexp(float64(base), n-1) * j
	if d >= float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(d)
}
