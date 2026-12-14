package plan

import (
	"errors"
	"testing"
)

func TestPlan_RejectsNonCanonicalUUIDLiterals(t *testing.T) {
	for _, bad := range []string{
		"550e8400e29b41d4a716446655440000",     // dashless
		"550e8400e29b-41d4-a716-446655440000",  // misplaced hyphens
		"550e8400-e29b-41d4-a716-44665544000g", // invalid hex
	} {
		if _, err := parseUUIDLiteral(bad); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("parseUUIDLiteral(%q) = %v, want ErrInvalidPlan", bad, err)
		}
	}
}
