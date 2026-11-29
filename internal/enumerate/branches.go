package enumerate

import (
	"context"
)

// rememberBranches records what each owned repository protects, alongside the default branch the
// listing carried, so the live set reads protected branches without anybody running a command, and
// reports those it could not read.
//
// Only owned repositories are asked: a protected branch is live because the operator's workflows run
// there with secrets, and nobody else's are. A read that fails records nothing, and the repository
// keeps the answer it had: not asked is not unprotected.
func (r *Readings) rememberBranches(ctx context.Context, owned []string, one *AccountEnumeration) ([]string, error) {
	if r.Branches == nil {
		return nil, nil
	}
	var unread []string
	for _, repository := range owned {
		branches, err := r.Branches(ctx, repository)
		if err != nil {
			unread = append(unread, repository)
			one.BranchesUnread++
			if one.BranchesUnreadWhy == "" {
				one.BranchesUnreadWhy = repository + ": " + err.Error()
			}
			continue
		}
		queue, err := r.Store.SetProtectedBranches(repository, branches)
		if err != nil {
			return unread, err
		}
		one.BranchesRead++
		one.ProtectedBranches += len(branches)
		one.BranchesQueued += queue.Queued
		one.BranchesDequeued += queue.Removed
	}
	return unread, nil
}
