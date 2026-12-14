package wal

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/mongo"
)

// A lookup that finds nothing reads as one sentence: no driver wording and
// no "not found" twice. errors.Is still sees the lookup's error.
func TestWrapNotFoundReadsAsOneSentence(t *testing.T) {
	for _, tc := range []struct {
		what string
		err  error
		want string
	}{
		{"merge plan 000000000000000000000000", mongo.ErrNoDocuments, "merge plan 000000000000000000000000 not found"},
		{`branch "nosuch"`, ErrBranchNotFound, `branch "nosuch" not found`},
		{`project "demo"`, ErrProjectNotFound, `project "demo" not found`},
	} {
		err := WrapNotFound(tc.what, tc.err)
		if err.Error() != tc.want {
			t.Errorf("WrapNotFound(%q, %v) = %q, want %q", tc.what, tc.err, err.Error(), tc.want)
		}
		if !errors.Is(err, tc.err) {
			t.Errorf("WrapNotFound(%q, %v) no longer matches %v with errors.Is", tc.what, tc.err, tc.err)
		}
	}
}

// Any other failure is not a missing thing: its text stays in the message.
func TestWrapNotFoundKeepsOtherErrors(t *testing.T) {
	cause := errors.New("connection refused")
	err := WrapNotFound(`project "demo"`, cause)
	if want := `project "demo" not found: connection refused`; err.Error() != want {
		t.Errorf("got %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, cause) {
		t.Error("errors.Is lost the cause")
	}
}
