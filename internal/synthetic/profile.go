package synthetic

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Profile is the distributions a world is drawn from. The built-in one is a guess; one measured from
// real organizations names them in Calibration, and a number taken against a world names its profile.
type Profile struct {
	Name string `json:"name"`
	// Calibration says what the distributions were measured from, and when; empty is unmeasured.
	Calibration string `json:"calibration,omitempty"`
	// Anchor is the simulation's start: every history before it is fixed, and anything after it
	// lands as the simulated clock passes.
	Anchor time.Time `json:"anchor"`
	// HistoryDays is how far back the oldest repository was created.
	HistoryDays int `json:"historyDays"`
	// Orgs are the organizations under study; their repository counts are split by weight.
	Orgs []OrgProfile `json:"orgs"`
	// SharedRepos holds each organization's own reusable workflows and composite actions.
	SharedRepos bool `json:"sharedRepos"`

	WorkflowsPerRepo     float64 `json:"workflowsPerRepo"`
	ExtraJobsPerWorkflow float64 `json:"extraJobsPerWorkflow"`
	CommitsPerRepo       float64 `json:"commitsPerRepo"`
	// ReusableShare is how often a job calls one of its organization's reusable workflows.
	ReusableShare float64 `json:"reusableShare"`
	// LocalActionShare is how often a repository keeps a composite action of its own.
	LocalActionShare float64 `json:"localActionShare"`
	// LockAdoption is how many repositories keep .github/workflows/actions.lock.
	LockAdoption float64 `json:"lockAdoption"`

	CommitKinds map[string]float64 `json:"commitKinds"`
	RefStyles   map[string]float64 `json:"refStyles"`
	Visibility  map[string]float64 `json:"visibility"`

	Archived float64 `json:"archived"`
	Fork     float64 `json:"fork"`
	Empty    float64 `json:"empty"`
	// CodeSecurity is how many private and internal repositories are licensed for code scanning;
	// ABOM reads no other's source.
	CodeSecurity float64 `json:"codeSecurity"`
	// DefaultSetup is how many repositories code scanning may read have default setup configured,
	// through their organization's configuration, and DefaultSetupActions how many of those analyze
	// Actions. A world holds no database GitHub built, so this decides what ABOM reads, never
	// what its workers analyze.
	DefaultSetup        float64 `json:"defaultSetup"`
	DefaultSetupActions float64 `json:"defaultSetupActions"`
	// ProtectedDefault is how many repositories protect their default branch.
	ProtectedDefault float64 `json:"protectedDefault"`
	// EdgeCases are rare shapes a real organization holds, by how often a repository holds each.
	EdgeCases map[string]float64 `json:"edgeCases"`

	// PushesPerRepoDay is how often a repository changes after Anchor, which is what change
	// ingestion is measured against.
	PushesPerRepoDay float64 `json:"pushesPerRepoDay"`
}

// OrgProfile is one organization's share of the world.
type OrgProfile struct {
	Name   string  `json:"name"`
	Weight float64 `json:"weight"`
}

// Commit kinds, the ways a repository changes.
const (
	KindSource         = "source"
	KindWorkflowEdit   = "workflow-edit"
	KindRefBump        = "ref-bump"
	KindLockRefresh    = "lock-refresh"
	KindWorkflowAdd    = "workflow-add"
	KindWorkflowRemove = "workflow-remove"
	KindActionAdd      = "action-add"
)

// Ref styles, the ways a workflow names a version.
const (
	RefMajor  = "major"
	RefSemver = "semver"
	RefSHA    = "sha"
	RefBranch = "branch"
)

// Edge cases.
const (
	EdgeDynamicUses  = "dynamic-uses"
	EdgeInvalidYAML  = "invalid-yaml"
	EdgeHugeWorkflow = "huge-workflow"
	EdgeLinkOut      = "link-out"
)

// Generation is the generator's, named in every world's ID: a change to what a seed, size, profile
// and pool make is a new world, never a different one under an old name.
const Generation = 2

// Owner is the reserved prefix of every account a world holds. GitHub refuses two hyphens in a row
// in an account name, so no world account can be a real one.
const Owner = "sim--"

// DefaultProfile is the unmeasured guess a world is drawn from until a calibration replaces it.
func DefaultProfile() Profile {
	return Profile{
		Name:                 "default",
		Anchor:               time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		HistoryDays:          730,
		Orgs:                 []OrgProfile{{Name: Owner + "enterprise", Weight: 1}},
		SharedRepos:          true,
		WorkflowsPerRepo:     3,
		ExtraJobsPerWorkflow: 0.4,
		CommitsPerRepo:       14,
		ReusableShare:        0.15,
		LocalActionShare:     0.12,
		LockAdoption:         0.2,
		CommitKinds: map[string]float64{KindSource: 0.62, KindWorkflowEdit: 0.12, KindRefBump: 0.12,
			KindLockRefresh: 0.04, KindWorkflowAdd: 0.05, KindWorkflowRemove: 0.02, KindActionAdd: 0.03},
		RefStyles:           map[string]float64{RefMajor: 0.6, RefSemver: 0.14, RefSHA: 0.22, RefBranch: 0.04},
		Visibility:          map[string]float64{"private": 0.7, "internal": 0.25, "public": 0.05},
		Archived:            0.05,
		Fork:                0.02,
		Empty:               0.01,
		CodeSecurity:        0.95,
		DefaultSetup:        0.35,
		DefaultSetupActions: 0.7,
		ProtectedDefault:    0.6,
		EdgeCases: map[string]float64{EdgeDynamicUses: 0.01, EdgeInvalidYAML: 0.005, EdgeHugeWorkflow: 0.002,
			EdgeLinkOut: 0.002},
		PushesPerRepoDay: 0.2,
	}
}

// ReadProfile reads a profile from a JSON file, over the defaults for anything it does not name.
func ReadProfile(path string) (Profile, error) {
	p := DefaultProfile()
	body, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return p, fmt.Errorf("reading the profile %s: %w", path, err)
	}
	return p, p.validate()
}

func (p Profile) validate() error {
	if len(p.Orgs) == 0 {
		return fmt.Errorf("profile %s names no organization", p.Name)
	}
	for _, o := range p.Orgs {
		if !strings.HasPrefix(o.Name, Owner) || o.Weight <= 0 {
			return fmt.Errorf("profile %s: organization %q must start %q and carry a weight", p.Name, o.Name, Owner)
		}
	}
	if p.Anchor.IsZero() || p.HistoryDays < 1 || p.CommitsPerRepo < 1 || p.WorkflowsPerRepo < 1 {
		return fmt.Errorf("profile %s needs an anchor, a history, and at least one commit and workflow a repository", p.Name)
	}
	return nil
}
