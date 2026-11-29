package expand

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// RefProbe resolves what a ref currently points at.
type RefProbe interface {
	Resolve(ctx context.Context, owner, repo, ref string) (string, error)
}

// Resolve reports the commit a ref points at without fetching any objects. An empty ref means
// the default branch.
//
// This is what makes drift detection affordable: a ref lookup costs a fraction of the clone and
// database build it decides whether to spend.
//
// The ref is not optional. Probing the default branch for a row that asked about `v4` compares
// two unrelated commits, so an unmoved tag reads as drifted, re-analyzes to the identical result
// and is due again next pass — a treadmill indistinguishable from real drift.
//
// An annotated tag reaches the same treadmill by its own route: it has an object of its own, and
// `ls-remote` reports that object, not the commit under it. `^{}` is asked for alongside the ref
// so the answer is comparable with the commit a checkout produces.
func (c *Checkout) Resolve(ctx context.Context, owner, repo, ref string) (string, error) {
	if ref == "" {
		ref = "HEAD"
	}
	names := exactRefs(ref)
	var out string
	for attempt := 0; ; attempt++ {
		ctx, err := c.as(ctx, owner)
		if err != nil {
			return "", err
		}
		if out, err = c.run(ctx, "", append([]string{"ls-remote", c.cloneURL(owner, repo)}, names...)...); err == nil {
			break
		}
		err = unavailable(ctx, out, opResolve+" %s/%s@%s: %s", owner, repo, ref, out)
		if attempt == 0 && c.rejected(ctx, err) {
			continue
		}
		return "", err
	}
	sha, ok := named(out, names)
	if !ok {
		return "", fmt.Errorf("%w: %w: %s/%s has no %s", ErrUnavailable, ErrReferenceMissing, owner, repo, ref)
	}
	return sha, nil
}

// exactRefs are the full names a reference can mean, in the order `git clone --branch` prefers
// them: a branch, then a tag's commit, then the tag itself. `ls-remote` matches a pattern against
// the end of every ref, so `v1` alone also answers with `refs/heads/releases/v1`.
func exactRefs(ref string) []string {
	if ref == "HEAD" {
		return []string{ref, ref + "^{}"}
	}
	if strings.HasPrefix(ref, "refs/") {
		return []string{ref + "^{}", ref}
	}
	return []string{"refs/heads/" + ref, "refs/tags/" + ref + "^{}", "refs/tags/" + ref}
}

// named picks the commit of the first of names that `ls-remote` listed exactly, so an annotated
// tag answers with the commit under it rather than its own object.
func named(out string, names []string) (string, bool) {
	listed := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && sha != "" {
			listed[name] = sha
		}
	}
	for _, name := range names {
		if sha, ok := listed[name]; ok {
			return sha, true
		}
	}
	return "", false
}

// RecheckStats summarizes a recheck pass.
type RecheckStats struct {
	Checked   int
	Drifted   int
	Unchanged int
	// Failed counts probes that could not be answered; the stored analysis stays valid.
	Failed      int
	Unavailable int
	// Back counts unavailable references that answered again and were put back.
	Back int
}

// Rechecker probes references whose analysis may be out of date, and those a read refused.
type Rechecker struct {
	// Expander is the crawl whose queue is probed, and what a reference that answers again goes back through.
	Expander *Expander
	Probe    RefProbe
	// Pace is the probing pool the sweep draws on, so its cost is metered like any other work.
	Pace *work.TokenPool
}

// Run probes dependencies whose ref may have moved since they were analyzed.
func (r *Rechecker) Run(ctx context.Context, ttl time.Duration, limit int) (RecheckStats, error) {
	q := r.Expander.Queue
	due, err := q.DueForRecheck(ttl, limit)
	if err != nil {
		return RecheckStats{}, err
	}
	var stats RecheckStats
	err = r.probe(ctx, due, &stats,
		func(item store.Recheck, err error) error { return q.Unavailable(item.Key(), reasonOf(err)) },
		func(item store.Recheck, sha string) error {
			moved, err := q.Observed(item.Key(), sha, store.Cause{Via: store.ViaSweep})
			if moved {
				stats.Drifted++
			} else {
				stats.Unchanged++
			}
			return err
		})
	return stats, err
}

// probe asks each due row where its reference points now, at the pool's pace, and hands what was
// refused and what answered on. A probe that failed otherwise leaves the row as it was: the stored
// analysis is still valid, and only knowledge of its freshness is missing.
func (r *Rechecker) probe(ctx context.Context, due []store.Recheck, stats *RecheckStats,
	refused func(store.Recheck, error) error, answered func(store.Recheck, string) error,
) error {
	for _, item := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.Pace.Take(ctx); err != nil {
			return err
		}
		stats.Checked++
		sha, err := r.Probe.Resolve(ctx, item.Owner, item.Repo, item.Requested)
		switch {
		case IsUnavailable(err):
			stats.Unavailable++
			err = refused(item, err)
		case err != nil:
			stats.Failed++
			err = nil
		default:
			err = answered(item, sha)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// probeable reports whether an unavailable row's reason is one a probe of its reference could
// change: a clone, a probe, or a probe that found no such reference. Anything else is an answer
// about what a commit holds, which only reading it again can.
func probeable(reason string) bool {
	switch reasonOp(reason) {
	case opClone, opResolve, opMissing:
		return true
	}
	return false
}

// Reprobe probes unavailable references, those not probed for every and every one owners hold, so
// one that answers again is put back. No event names a dependency, so without this nothing would
// ever look at one again. Still refused, it keeps the reason its read recorded and is probed again
// after every; unanswered, it stays as it was and is probed again next pass.
func (r *Rechecker) Reprobe(ctx context.Context, every time.Duration, owners []string, limit int) (RecheckStats, error) {
	q := r.Expander.Queue
	due, err := q.DueForReprobe(every, owners, limit, probeable)
	if err != nil {
		return RecheckStats{}, err
	}
	var stats RecheckStats
	err = r.probe(ctx, due, &stats,
		func(item store.Recheck, _ error) error { return q.Touch(item.Key()) },
		func(item store.Recheck, _ string) error {
			stats.Back++
			_, _, err := r.Expander.PutBack([]store.NodeRef{{NodeKey: item.NodeKey, Ref: item.Requested}})
			return err
		})
	return stats, err
}

// The causes an unavailable row can be named with: only a change of access heals the first, and
// nothing ABOM or you do heals the second.
const (
	CauseAccess = "access"
	CauseAbsent = "absent"
)

// Cause names why an unavailable row's reference could not be read, from what Git or a probe said,
// and is empty for any other reason: those were not worded by Git, and their own text says what
// they are.
func Cause(reason string) string {
	switch reasonOp(reason) {
	case opMissing:
		return CauseAbsent
	case opClone, opFetch, opResolve:
		switch classifyFailure(reason) {
		case failAccess:
			return CauseAccess
		case failAbsent:
			return CauseAbsent
		}
	}
	return ""
}
