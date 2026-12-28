// Package sandbox manages checked-out branches with an optional scoped
// MongoDB credential. A sweep reclaims expired branches.
package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/checkout"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/mongo"
)

// DefaultTTL bounds sandboxes that don't specify one.
const DefaultTTL = time.Hour

// MaxTTL bounds a sandbox's lifetime, whether it is created, adopted from a
// pin or extended, on every surface. A sandbox meant to live longer is kept.
const MaxTTL = 365 * 24 * time.Hour

// maxTTLMinutes is MaxTTL in the minutes REST and MCP requests carry.
const maxTTLMinutes = 365 * 24 * 60

// ErrTTLTooLarge is returned for a TTL beyond MaxTTL.
var ErrTTLTooLarge = fmt.Errorf("ttl_minutes is too large: at most %d (a year); to keep a sandbox for good, use keep", maxTTLMinutes)

// ValidateTTL refuses a TTL beyond MaxTTL.
func ValidateTTL(ttl time.Duration) error {
	if ttl > MaxTTL {
		return ErrTTLTooLarge
	}
	return nil
}

// TTLFromMinutes converts a minutes count from a request into a TTL. It
// refuses a value that is not a positive number, and one beyond MaxTTL,
// before the conversion, because a float64 too large for time.Duration
// wraps around into a wrong date.
func TTLFromMinutes(minutes float64) (time.Duration, error) {
	if math.IsNaN(minutes) || math.IsInf(minutes, 0) || minutes <= 0 {
		return 0, fmt.Errorf("ttl_minutes must be positive")
	}
	if minutes > maxTTLMinutes {
		return 0, ErrTTLTooLarge
	}
	ttl := time.Duration(minutes * float64(time.Minute))
	if ttl <= 0 {
		// A tiny positive value (e.g. 1e-12) rounds to zero nanoseconds.
		return 0, fmt.Errorf("ttl_minutes must be positive")
	}
	return ttl, nil
}

// Service creates and reaps sandbox branches.
type Service struct {
	branches *branchwal.BranchService
	checkout *checkout.Service
}

// NewService creates a sandbox service.
func NewService(branches *branchwal.BranchService, co *checkout.Service) *Service {
	return &Service{branches: branches, checkout: co}
}

// Info describes a created sandbox.
type Info struct {
	BranchID      string
	BranchName    string
	PhysicalDB    string
	ExpiresAt     time.Time
	ForkedFrom    string
	ForkLSN       int64
	CredentialURI string `json:"-" bson:"-"`
	// Indexes and IndexNotes report the secondary indexes the checkout built.
	Indexes    int
	IndexNotes []string
}

// Create forks a sandbox branch from the given parent, checks it out and
// stamps the TTL. The returned physical database is what the agent
// connects to; run the ingester (argon watch) to capture its writes.
func (s *Service) Create(ctx context.Context, projectID, parentBranchID, name string, ttl time.Duration) (*Info, error) {
	return s.create(ctx, projectID, parentBranchID, name, ttl, nil)
}

// CreateWithCredential issues one database-local MongoDB user after checkout.
func (s *Service) CreateWithCredential(ctx context.Context, projectID, parentBranchID, name string, ttl time.Duration, baseURI string) (*Info, error) {
	if err := s.checkout.RequireSandboxAuthentication(ctx); err != nil {
		return nil, err
	}
	return s.create(ctx, projectID, parentBranchID, name, ttl, &baseURI)
}

func (s *Service) create(ctx context.Context, projectID, parentBranchID, name string, ttl time.Duration, baseURI *string) (*Info, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if err := ValidateTTL(ttl); err != nil {
		return nil, err
	}
	if name == "" {
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			return nil, fmt.Errorf("failed to generate sandbox name: %w", err)
		}
		name = "sandbox-" + hex.EncodeToString(suffix)
	}

	parent, err := s.branches.GetBranchByID(parentBranchID)
	if err != nil {
		return nil, fmt.Errorf("parent branch not found: %w", err)
	}

	var branch *wal.Branch
	var expires time.Time
	if baseURI != nil {
		expires = time.Now().Add(ttl)
		branch, err = s.branches.CreateCredentialSandbox(projectID, name, parent.ID, expires)
	} else {
		branch, err = s.branches.CreateSandbox(projectID, name, parent.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fork sandbox: %w", err)
	}

	if baseURI == nil {
		expires = time.Now().Add(ttl)
		if err := s.branches.SetExpiry(branch.ID, &expires); err != nil {
			return nil, s.removeFailed(branch, false, fmt.Errorf("failed to stamp sandbox TTL: %w", err))
		}
	}

	info, err := s.checkout.Checkout(ctx, branch.ID)
	if err != nil {
		return nil, s.removeFailed(branch, false, fmt.Errorf("failed to check the sandbox out: %w", err))
	}

	var uri string
	if baseURI != nil {
		var mayExist bool
		uri, mayExist, err = s.checkout.IssueSandboxCredential(ctx, branch, *baseURI)
		if err != nil {
			return nil, s.removeFailed(branch, mayExist, err)
		}
	}
	return &Info{
		BranchID:      branch.ID,
		BranchName:    branch.Name,
		PhysicalDB:    info.PhysicalDB,
		Indexes:       info.Indexes,
		IndexNotes:    info.IndexNotes,
		ExpiresAt:     expires,
		ForkedFrom:    parent.Name,
		ForkLSN:       branch.BaseLSN,
		CredentialURI: uri,
	}, nil
}

// Adopt turns an existing, not-yet-live branch into a sandbox: stamps the
// TTL and checks it out. This is how sandboxes are created from a
// historical point (a pin) — the branch is forked at the pinned LSN by the
// restore service first, then adopted here. Adopt owns that branch from
// then on: if it fails, the branch is removed, as a failed Create removes
// its fork.
func (s *Service) Adopt(ctx context.Context, branchID string, ttl time.Duration) (*Info, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if err := ValidateTTL(ttl); err != nil {
		return nil, err
	}
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return nil, fmt.Errorf("branch not found: %w", err)
	}
	forkedFrom := ""
	if branch.ParentID != "" {
		if parent, err := s.branches.GetBranchByID(branch.ParentID); err == nil {
			forkedFrom = parent.Name
		}
	}

	expires := time.Now().Add(ttl)
	if err := s.branches.SetExpiry(branch.ID, &expires); err != nil {
		return nil, s.removeFailed(branch, true, fmt.Errorf("failed to stamp sandbox TTL: %w", err))
	}
	info, err := s.checkout.Checkout(ctx, branch.ID)
	if err != nil {
		return nil, s.removeFailed(branch, true, fmt.Errorf("failed to check the sandbox out: %w", err))
	}
	return &Info{
		BranchID:   branch.ID,
		BranchName: branch.Name,
		PhysicalDB: info.PhysicalDB,
		Indexes:    info.Indexes,
		IndexNotes: info.IndexNotes,
		ExpiresAt:  expires,
		ForkedFrom: forkedFrom,
		ForkLSN:    branch.BaseLSN,
	}, nil
}

// removeFailed cleans up with a fresh context because the create request
// may have been interrupted after MongoDB created the user.
func (s *Service) removeFailed(branch *wal.Branch, userMayExist bool, cause error) error {
	if branch.SandboxUsername != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := s.checkout.DiscardFailedSandbox(ctx, branch.ID, userMayExist)
		if err != nil {
			// If the branch is gone, someone discarded it while it was
			// being set up, whatever step of the cleanup noticed: nothing
			// of this create is left, and its name may be another
			// sandbox's by now.
			if _, getErr := s.branches.GetBranchByID(branch.ID); errors.Is(getErr, mongo.ErrNoDocuments) {
				return cause
			}
			return fmt.Errorf("%w; cleanup of sandbox %q failed (%v): retry argon sandbox discard -b %s", cause, branch.Name, err, branch.Name)
		}
	}
	// By ID: the name may belong to another sandbox by now, created after
	// someone discarded this one while it was still being set up.
	err := s.branches.DeleteBranchByID(branch.ID)
	if errors.Is(err, branchwal.ErrBranchNotFound) {
		// Already removed; nothing of this create is left.
		return cause
	}
	if err != nil {
		remove := "argon sandbox discard -b "
		if !branch.IsSandbox() {
			// Adopt may have failed before it could mark the branch.
			remove = "argon branches delete "
		}
		return fmt.Errorf("%w; the sandbox branch %q was left behind and could not be removed (%v): remove it with %s%s", cause, branch.Name, err, remove, branch.Name)
	}
	return cause
}

// Extend pushes a sandbox's expiry further out from now.
func (s *Service) Extend(ctx context.Context, branchID string, ttl time.Duration) (time.Time, error) {
	if ttl <= 0 {
		return time.Time{}, fmt.Errorf("sandbox TTL extension must be positive")
	}
	if err := ValidateTTL(ttl); err != nil {
		return time.Time{}, err
	}
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return time.Time{}, fmt.Errorf("sandbox not found: %w", err)
	}
	if branch.ExpiresAt == nil {
		return time.Time{}, fmt.Errorf("branch %s is not a sandbox (no TTL)", branch.Name)
	}
	expires := time.Now().Add(ttl)
	if err := s.branches.SetExpiry(branch.ID, &expires); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

// Keep removes the TTL, converting the sandbox into an ordinary branch.
// A branch without a TTL is not a sandbox, so keeping it is an error, as
// it is for Extend. That includes a second Keep on the same sandbox.
// SetExpiry stays the last step, so a sweep that already claimed the
// sandbox still wins.
func (s *Service) Keep(ctx context.Context, branchID string) error {
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return fmt.Errorf("sandbox not found: %w", err)
	}
	if branch.ExpiresAt == nil {
		return fmt.Errorf("branch %s is not a sandbox (no TTL)", branch.Name)
	}
	return s.branches.SetExpiry(branch.ID, nil)
}

// Discard releases and deletes a sandbox immediately, including one that
// Keep made permanent. It refuses a branch that was never a sandbox.
func (s *Service) Discard(ctx context.Context, branchID string) error {
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return fmt.Errorf("sandbox not found: %w", branchwal.NotFound(err))
	}
	if !branch.IsSandbox() {
		return fmt.Errorf("branch %s is not a sandbox: to delete it, use argon branches delete", branch.Name)
	}
	return s.discard(ctx, branchID, nil)
}

// DeleteBranch releases and deletes any branch, sandbox or not. Deletion
// reclaims its WAL entries and snapshots through the branch delete hook.
func (s *Service) DeleteBranch(ctx context.Context, branchID string) error {
	return s.discard(ctx, branchID, nil)
}

func (s *Service) discard(ctx context.Context, branchID string, expiredBefore *time.Time) error {
	// Another discard, or the sweeper, may remove the sandbox at any of
	// these steps; each then answers "branch not found", not the driver's
	// "no documents".
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return fmt.Errorf("sandbox not found: %w", branchwal.NotFound(err))
	}
	if err := s.branches.RequireDeletable(branchID); err != nil {
		if expiredBefore != nil && errors.Is(err, branchwal.ErrBranchHasChildren) {
			// The branch stays for its children; its database and
			// credential are what the TTL promised to reclaim. A pin
			// still protects it, whatever else it has.
			if err := s.branches.RequireReclaimable(branchID); err != nil {
				return branchwal.NotFound(err)
			}
			if err := s.reclaim(ctx, branch, *expiredBefore); err != nil {
				return err
			}
			return errKeptForChildren
		}
		return branchwal.NotFound(err)
	}
	if branch.IsLive() || branch.SandboxUsername != "" {
		if expiredBefore != nil && branch.SandboxUsername != "" {
			err = s.checkout.DiscardExpired(ctx, branch.ID, *expiredBefore)
		} else {
			err = s.checkout.Discard(ctx, branch.ID)
		}
		if err != nil {
			// Whatever step of the release noticed, if the sandbox is gone
			// by now, that is the answer.
			if _, getErr := s.branches.GetBranchByID(branch.ID); errors.Is(getErr, mongo.ErrNoDocuments) {
				err = branchwal.ErrBranchNotFound
			}
			return fmt.Errorf("failed to release the sandbox: %w", branchwal.NotFound(err))
		}
	}
	// By ID, never by name: another sandbox may have taken the name.
	return s.branches.DeleteBranchByID(branch.ID)
}

// errKeptForChildren is what discard returns for an expired sandbox that
// was reclaimed but whose branch record stays for its children.
var errKeptForChildren = errors.New("reclaimed, branch kept for its children")

// reclaim releases an expired sandbox's physical database and revokes its
// credential without deleting the branch. A sandbox without a credential
// that an earlier sweep released has nothing left. One with a credential is
// always revoked again: SandboxRevoking only says revocation began, and
// dropping an absent user is a no-op, so a failed dropUser is retried.
func (s *Service) reclaim(ctx context.Context, branch *wal.Branch, before time.Time) error {
	if !branch.IsLive() && branch.PhysicalDB == "" && branch.SandboxUsername == "" {
		return nil
	}
	var err error
	if branch.SandboxUsername != "" {
		err = s.checkout.ReclaimExpired(ctx, branch.ID, before)
	} else {
		err = s.checkout.Discard(ctx, branch.ID)
	}
	if err != nil {
		if _, getErr := s.branches.GetBranchByID(branch.ID); errors.Is(getErr, mongo.ErrNoDocuments) {
			err = branchwal.ErrBranchNotFound
		}
		return fmt.Errorf("failed to release the sandbox: %w", branchwal.NotFound(err))
	}
	return nil
}

// SkippedSandbox identifies an expired sandbox and why it could not be
// reaped. Children names the branches that keep it.
type SkippedSandbox struct {
	Branch   string   `json:"branch"`
	Reason   string   `json:"reason"`
	Children []string `json:"children,omitempty"`
}

// SweepReport summarizes one reaping pass.
type SweepReport struct {
	Reaped  []string         `json:"reaped"`
	Skipped []SkippedSandbox `json:"skipped"`
}

// Sweep discards every expired sandbox in a project. An expired sandbox
// with live children cannot be deleted, because children pin their parents.
// Its database and credential are still released, and it is reported as
// skipped with the children's names; a later sweep reports it again.
func (s *Service) Sweep(ctx context.Context, projectID string) (*SweepReport, error) {
	branches, err := s.branches.ListBranches(projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list branches: %w", err)
	}

	now := time.Now()
	report := &SweepReport{Reaped: []string{}, Skipped: []SkippedSandbox{}}
	for _, branch := range branches {
		if !branch.IsExpired(now) {
			continue
		}
		if err := s.discard(ctx, branch.ID, &now); errors.Is(err, errKeptForChildren) {
			// Listed now, not from the snapshot: a child may have been
			// forked since the sweep began.
			names := s.childNames(projectID, branch.ID)
			reason := "expired: database and credential released, branch kept because it has child branches"
			if len(names) > 0 {
				reason += ": " + strings.Join(names, ", ")
			}
			report.Skipped = append(report.Skipped, SkippedSandbox{Branch: branch.Name, Reason: reason, Children: names})
			continue
		} else if err != nil {
			report.Skipped = append(report.Skipped, SkippedSandbox{Branch: branch.Name, Reason: err.Error()})
			continue
		}
		report.Reaped = append(report.Reaped, branch.Name)
	}
	return report, nil
}

func (s *Service) childNames(projectID, parentID string) []string {
	branches, err := s.branches.ListBranches(projectID)
	if err != nil {
		return nil
	}
	var names []string
	for _, b := range branches {
		if b.ParentID == parentID {
			names = append(names, b.Name)
		}
	}
	return names
}

// ListSandboxes returns a project's live sandbox branches (TTL-stamped).
func (s *Service) ListSandboxes(ctx context.Context, projectID string) ([]*wal.Branch, error) {
	branches, err := s.branches.ListBranches(projectID)
	if err != nil {
		return nil, err
	}
	sandboxes := make([]*wal.Branch, 0)
	for _, b := range branches {
		if b.ExpiresAt != nil {
			sandboxes = append(sandboxes, b)
		}
	}
	return sandboxes, nil
}
