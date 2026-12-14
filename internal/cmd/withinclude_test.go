package cmd

import (
	"slices"
	"testing"
)

// Without --include-author, the parts of a state file name are those of
// the watches started before the flag existed, so that they resume.
func TestWithInclude(t *testing.T) {
	if got := withInclude(nil, "a", "b"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("withInclude(nil) = %q, want [a b]", got)
	}
	if got := withInclude([]string{"@sa", "sa"}, "a"); !slices.Equal(got, []string{"a", "include=sa"}) {
		t.Errorf("withInclude([@sa sa]) = %q, want [a include=sa]", got)
	}
}
