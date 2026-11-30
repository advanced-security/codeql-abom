package store

import "time"

// Frontier persists queue operations on the store's single writer.
type Frontier interface {
	Enqueue([]Item) (int, error)
	Rescore() error
	Claim(int) ([]Item, error)
	ReclaimStale(lease time.Duration, held ...string) (int, error)
	ReclaimOrphaned() (int, error)
	NextAttemptAt() (time.Time, bool, error)
	Complete(Key, Resolution) error
	DueForRecheck(time.Duration, int) ([]Recheck, error)
	DueForReprobe(time.Duration, []string, int, func(string) bool) ([]Recheck, error)
	Touch(Key) error
	MarkStale(Key, string, Cause) error
	Observed(Key, string, Cause) (bool, error)
	ReviewDependencies(Key, bool) error
	Release(Key) error
	Fail(Key, string) error
	Unavailable(Key, string) error
	Nothing(Key, string, string, string) error
	Stats() (map[string]int, error)
	AwaitCodeScanning(Key, string, time.Time) (bool, error)
	CodeScanningAnalyzed(string, string) ([]Key, error)
	ReleaseCodeScanningHolds(string) ([]Key, error)
	Expedite(...string) (int, error)
	ExpediteRefs([]NodeRef) (int, error)
	HoldResynced([]NodeRef, time.Time) (int, error)
	ReleaseResynced([]NodeRef) (int, error)
	Reclassify(Classification) (int, error)
	Completeness() ([]DepthProgress, error)
	StuckAfterAttempts() int
	DepthLimit() int
	Drained() (bool, error)
	Stages() (QueueStages, error)
	Inside() (func(string) bool, error)
}

func (s *Store) Frontier(opts FrontierOptions) Frontier {
	return &Queue{Store: s, FrontierOptions: opts}
}

var _ Frontier = (*Queue)(nil)
