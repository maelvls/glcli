package inbox

import (
	"slices"
	"testing"

	"github.com/maelvls/glcli/internal/gitlab"
)

// GitLab writes the "added N commits" note after the diff version, from a
// worker: when someone pushes right after me, my note can come after
// their version. Their push must still be new_commits.
func TestPushRightAfterMineIsNotMine(t *testing.T) {
	const mySHA, bobSHA = "aaaaaaaa11111111", "bbbbbbbb22222222"
	mineV := gitlab.Version{ID: 5, CreatedAt: at(5), BaseCommitSHA: "base", HeadCommitSHA: mySHA, PatchIDSHA: "B"}
	bobV := gitlab.Version{ID: 6, CreatedAt: at(6), BaseCommitSHA: "base", HeadCommitSHA: bobSHA, PatchIDSHA: "C"}
	named := func(id int, user string, min int, sha string) gitlab.Note {
		return note(id, user, min, "added 1 commit\n\n<ul><li>"+sha[:8]+" - Fix</li></ul>", true)
	}
	early := mineV
	early.CreatedAt = at(4)
	comment := note(1, "me", 3, "nit", false)
	tests := []struct {
		name     string
		versions []gitlab.Version
		notes    []gitlab.Note
		want     []string
		at       int
	}{
		{
			name:     "notes name the commits: mine is mine, theirs is new",
			versions: []gitlab.Version{bobV, mineV, version(2, "A")},
			notes:    []gitlab.Note{comment, named(2, "me", 7, mySHA), named(3, "bob", 8, bobSHA)},
			want:     []string{"new_commits"}, at: 6,
		},
		{
			name:     "notes name the commits, theirs not written yet",
			versions: []gitlab.Version{bobV, mineV, version(2, "A")},
			notes:    []gitlab.Note{comment, named(2, "me", 7, mySHA)},
			want:     []string{"new_commits"}, at: 6,
		},
		{
			name:     "notes name no commit: two pushes in one window are not mine",
			versions: []gitlab.Version{bobV, mineV, version(2, "A")},
			notes:    []gitlab.Note{comment, pushBy(2, "me", 7), pushBy(3, "bob", 8)},
			want:     []string{"new_commits"}, at: 6,
		},
		{
			name:     "my comment between my version and its note, written after theirs",
			versions: []gitlab.Version{bobV, early, version(2, "A")},
			notes:    []gitlab.Note{comment, note(4, "me", 5, "see above", false), named(2, "me", 7, mySHA)},
			want:     []string{"new_commits"}, at: 6,
		},
		{
			name:     "the same, notes name no commit",
			versions: []gitlab.Version{bobV, early, version(2, "A")},
			notes:    []gitlab.Note{comment, note(4, "me", 5, "see above", false), pushBy(2, "me", 7), pushBy(3, "bob", 8)},
			want:     []string{"new_commits"}, at: 6,
		},
		{
			name:     "my push alone, named: nothing",
			versions: []gitlab.Version{mineV, version(2, "A")},
			notes:    []gitlab.Note{comment, named(2, "me", 5, mySHA)},
		},
	}
	for _, tt := range tests {
		for _, mode := range []struct {
			name    string
			trusted func() bool
		}{{"patch IDs trusted", yes}, {"patch IDs not trusted", func() bool { return false }}} {
			s := snap("bob", tt.notes...)
			s.Versions = tt.versions
			got := reviewItemWith(s, me, mode.trusted)
			if !slices.Equal(got.Reasons, tt.want) {
				t.Errorf("%s, %s: reasons = %v, want %v", tt.name, mode.name, got.Reasons, tt.want)
			}
			if len(tt.want) != 0 && !got.At.Equal(at(tt.at)) {
				t.Errorf("%s, %s: at = %v, want %v", tt.name, mode.name, got.At, at(tt.at))
			}
		}
	}
}
