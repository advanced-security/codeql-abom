package simgithub

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// landing is a commit made during the run, and when.
type landing struct {
	sha  string
	kind string
	at   time.Time
	// index is the commit's place in its repository's history.
	index int
}

// pending is a repository's next commit, ordered by when the clock reaches it. Its times are read
// again when it lands rather than held, since a year of them for every repository outgrows the heap.
type pending struct {
	at    time.Time
	repo  *synthetic.Repo
	index int
}

type due []pending

func (d due) Len() int           { return len(d) }
func (d due) Less(i, j int) bool { return d[i].at.Before(d[j].at) }
func (d due) Swap(i, j int)      { d[i], d[j] = d[j], d[i] }
func (d *due) Push(x any)        { *d = append(*d, x.(pending)) }
func (d *due) Pop() any {
	old := *d
	p := old[len(old)-1]
	*d = old[:len(old)-1]
	return p
}

// Deliver pushes each commit of the world as the clock reaches it, checking every second, until ctx
// ends.
func (s *Server) Deliver(ctx context.Context) {
	next := s.queue()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.step(next)
			}
		}
	}()
}

// queue is every repository's next commit from now. A commit the clock has already reached was made
// before the run, and is listed rather than pushed.
func (s *Server) queue() *due {
	next := &due{}
	now := s.Now()
	for _, org := range s.World.Orgs() {
		for _, r := range s.World.Repositories(org) {
			times := r.Times()
			if i := synthetic.Head(times, now) + 1; i > 0 && i < len(times) {
				*next = append(*next, pending{at: times[i], repo: r, index: i})
			}
		}
	}
	heap.Init(next)
	return next
}

// step pushes every commit in next the clock has reached, and queues each repository's following one.
func (s *Server) step(next *due) {
	now := s.Now()
	for next.Len() > 0 && !(*next)[0].at.After(now) {
		p := heap.Pop(next).(pending)
		s.pushed(p.repo, p.index)
		if times := p.repo.Times(); p.index+1 < len(times) {
			heap.Push(next, pending{at: times[p.index+1], repo: p.repo, index: p.index + 1})
		}
	}
}

// pushed delivers commit i of repo as a push to its default branch and records that it landed.
func (s *Server) pushed(repo *synthetic.Repo, i int) {
	h := s.cache.get(repo)
	if h.err != nil || i < 1 || i >= len(h.ids) {
		return
	}
	at := h.times[i].UTC().Format(time.RFC3339)
	body, err := json.Marshal(map[string]any{
		"ref": "refs/heads/main", "before": h.ids[i-1], "after": h.ids[i],
		"created": false, "deleted": false, "forced": false,
		"repository": map[string]any{"id": repo.ID, "name": repo.Name, "full_name": repo.FullName(),
			"private": repo.Visibility != "public", "default_branch": "main",
			"owner": map[string]any{"login": repo.Owner, "id": repo.OwnerID}},
		"installation": map[string]any{"id": s.installationID(repo.Owner)},
		"sender":       map[string]any{"login": "sim-pusher", "id": 1},
		"head_commit":  map[string]any{"id": h.ids[i], "timestamp": at, "message": h.rendered[i].Message},
	})
	if err != nil {
		return
	}
	if s.Relay != "" {
		// The same commit is the same delivery, so a restarted simulator's resend is taken once.
		id := fnv.New64a()
		_, _ = id.Write([]byte(s.World.ID + "\x00" + repo.FullName() + "\x00" + h.ids[i]))
		s.publish("push", fmt.Sprintf("sim-%016x", id.Sum64()), body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.landed == nil {
		s.landed, s.commits = map[string][]landing{}, map[string]int64{}
	}
	key := strings.ToLower(repo.FullName())
	s.landed[key] = append(s.landed[key], landing{sha: h.ids[i], kind: h.rendered[i].Kind, at: s.wall(), index: i})
	s.commits[cmp.Or(h.rendered[i].Kind, "other")]++
}
