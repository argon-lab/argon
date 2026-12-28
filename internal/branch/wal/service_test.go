package wal

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/internal/wal"
)

func TestFormatActiveChildrenError(t *testing.T) {
	t.Run("two children", func(t *testing.T) {
		err := formatActiveChildrenError([]string{"fromv1", "v1-run-5e21006d"}, 0)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected errors.Is(err, ErrBranchHasChildren), got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{
			"cannot delete branch with active children: fromv1, v1-run-5e21006d",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error %q to contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "more") {
			t.Errorf("unexpected overflow suffix in %q", msg)
		}
	})

	t.Run("capped list with overflow", func(t *testing.T) {
		err := formatActiveChildrenError([]string{"c1", "c2", "c3", "c4", "c5"}, 3)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected errors.Is(err, ErrBranchHasChildren), got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{"c1, c2, c3, c4, c5", "and 3 more"} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error %q to contain %q", msg, want)
			}
		}
	})

	t.Run("empty fallback", func(t *testing.T) {
		err := formatActiveChildrenError(nil, 0)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected ErrBranchHasChildren, got %v", err)
		}
	})
}

func TestCreateBranchRejectsBlankName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameEmpty) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameEmpty", name, err)
		}
	}
}

func TestCreateBranchRejectsDotSegments(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{".", ".."} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameDot) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameDot", name, err)
		}
		if _, err := s.CreateCredentialSandbox("project", name, "", time.Now().Add(time.Hour)); !errors.Is(err, ErrBranchNameDot) {
			t.Errorf("CreateCredentialSandbox(%q) err = %v, want ErrBranchNameDot", name, err)
		}
		if err := s.CreateBranchWithData(&wal.Branch{ProjectID: "project", Name: name}); !errors.Is(err, ErrBranchNameDot) {
			t.Errorf("CreateBranchWithData(%q) err = %v, want ErrBranchNameDot", name, err)
		}
	}
}

func TestCreateBranchRejectsSlashInName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"x y/z#1?", "feature/a", "/", "a/"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
		if _, err := s.CreateCredentialSandbox("project", name, "", time.Now().Add(time.Hour)); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateCredentialSandbox(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
		// Pins and LSN restores create their branch through CreateBranchWithData.
		if err := s.CreateBranchWithData(&wal.Branch{ProjectID: "project", Name: name}); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateBranchWithData(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
	}
}
