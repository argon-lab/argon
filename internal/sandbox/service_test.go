package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateTTLBoundsAtOneYear(t *testing.T) {
	if err := ValidateTTL(MaxTTL); err != nil {
		t.Fatalf("ValidateTTL(one year) = %v; want nil", err)
	}
	if err := ValidateTTL(MaxTTL + time.Second); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("ValidateTTL(one year + 1s) = %v; want a too large error", err)
	}
}

// create, Adopt and Extend refuse an oversized TTL before they touch the
// database, so a Service with no backing stores is enough to test that.
func TestCreateAdoptExtendRefuseTTLBeyondOneYear(t *testing.T) {
	service := &Service{}
	ctx := context.Background()
	ttl := MaxTTL + time.Second
	if _, err := service.create(ctx, "proj", "parent", "name", ttl, nil); !errors.Is(err, ErrTTLTooLarge) {
		t.Errorf("create(%s) = %v; want ErrTTLTooLarge", ttl, err)
	}
	if _, err := service.Adopt(ctx, "branch", ttl); !errors.Is(err, ErrTTLTooLarge) {
		t.Errorf("Adopt(%s) = %v; want ErrTTLTooLarge", ttl, err)
	}
	if _, err := service.Extend(ctx, "branch", ttl); !errors.Is(err, ErrTTLTooLarge) {
		t.Errorf("Extend(%s) = %v; want ErrTTLTooLarge", ttl, err)
	}
}

func TestExtendRejectsNonPositiveTTL(t *testing.T) {
	service := &Service{}
	for _, ttl := range []time.Duration{0, -time.Minute} {
		if _, err := service.Extend(context.Background(), "branch", ttl); err == nil {
			t.Errorf("Extend(%s) succeeded; want an error", ttl)
		}
	}
}
