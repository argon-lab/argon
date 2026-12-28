package wal

import (
	"context"
	"errors"
	"testing"

	"github.com/argon-lab/argon/v2/internal/wal"
)

func TestCreateProjectRejectsBlankName(t *testing.T) {
	s := &ProjectService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateProject(name); !errors.Is(err, wal.ErrProjectNameEmpty) {
			t.Errorf("CreateProject(%q) err = %v, want ErrProjectNameEmpty", name, err)
		}
	}
}

func TestCreateProjectRejectsSlashInName(t *testing.T) {
	s := &ProjectService{}
	for _, name := range []string{"a/b", "/", "team/", "a%2Fb/c"} {
		_, err := s.CreateProject(name)
		if !errors.Is(err, wal.ErrProjectNameSlash) {
			t.Errorf("CreateProject(%q) err = %v, want ErrProjectNameSlash", name, err)
			continue
		}
		if err.Error() != "project name must not contain '/'" {
			t.Errorf("CreateProject(%q) message = %q", name, err.Error())
		}
	}
}

func TestProjectNameRejectsDotSegments(t *testing.T) {
	s := &ProjectService{}
	for _, name := range []string{".", ".."} {
		if _, err := s.CreateProject(name); !errors.Is(err, wal.ErrProjectNameDot) {
			t.Errorf("CreateProject(%q) err = %v, want ErrProjectNameDot", name, err)
		}
		if _, err := s.BeginImport(context.Background(), name); !errors.Is(err, wal.ErrProjectNameDot) {
			t.Errorf("BeginImport(%q) err = %v, want ErrProjectNameDot", name, err)
		}
	}
	for _, name := range []string{"...", ".hidden", "v1..2", "a."} {
		if err := validateProjectName(name); err != nil {
			t.Errorf("validateProjectName(%q) = %v, want nil", name, err)
		}
	}
}

func TestBeginImportRejectsInvalidNamesBeforeTouchingTheDatabase(t *testing.T) {
	s := &ProjectService{}
	for name, want := range map[string]error{"a/b": wal.ErrProjectNameSlash, "/": wal.ErrProjectNameSlash, " ": wal.ErrProjectNameEmpty, "": wal.ErrProjectNameEmpty} {
		if _, err := s.BeginImport(context.Background(), name); !errors.Is(err, want) {
			t.Errorf("BeginImport(%q) err = %v, want %v", name, err, want)
		}
	}
}
