package telemetry

import "testing"

// A quantile is read off its histogram's buckets by interpolating within the one it falls in, so a wide
// bucket misstates it. Between a second and an hour, where stages and changes are timed, no bucket may
// end past half again where it begins.
func TestNoBucketIsWiderThanAQuantileCanBeReadFrom(t *testing.T) {
	for name, buckets := range map[string][]float64{"stage": StageBuckets, "lag": LagBuckets} {
		for i := 1; i < len(buckets); i++ {
			low, high := buckets[i-1], buckets[i]
			if high <= low {
				t.Errorf("%s buckets are out of order at %v, %v", name, low, high)
			}
			if low >= 1 && low < 3600 && high > 1.5*low {
				t.Errorf("the %s bucket from %vs to %vs is %.1f times as wide as it starts", name, low, high, high/low)
			}
		}
		if first, last := buckets[0], buckets[len(buckets)-1]; first > 1 || last < 3600 {
			t.Errorf("%s buckets span %vs to %vs, short of a second to an hour", name, first, last)
		}
	}
}

// What took no time reads as under a millisecond, not as most of the first bucket: with stage buckets
// starting at 5 ms, a Kubernetes rate limiter nobody waited on read 4.75 ms at p95 in every series, and
// a dispatch of microseconds read 3 ms.
func TestAStageThatTookNoTimeReadsAsUnderAMillisecond(t *testing.T) {
	if p95 := 0.95 * StageBuckets[0]; p95 >= 0.001 {
		t.Errorf("a stage every sample of which took no time reads %.2f ms at p95; want under a millisecond", p95*1000)
	}
}
