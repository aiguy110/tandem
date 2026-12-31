package app

import (
	"fmt"
	"io"
	"strings"

	tandem "github.com/aiguy110/tandem"
	"github.com/aiguy110/tandem/internal/updater"
)

const releaseNotesUsage = "usage: tandem release-notes [VERSION|--since VERSION]"

// runReleaseNotes prints one release's text exactly as written, which the
// release workflow publishes on GitHub, or every release after a version.
func runReleaseNotes(args []string, stdout, stderr io.Writer) int {
	all, err := updater.LoadNotes(tandem.ReleaseNotes)
	if err != nil {
		fmt.Fprintf(stderr, "release notes: %v\n", err)
		return 1
	}
	switch {
	case len(args) == 0 && len(all) > 0:
		printNotes(stdout, all[len(all)-1])
		return 0
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		tag := "v" + strings.TrimPrefix(args[0], "v")
		for _, notes := range all {
			if notes.Version == tag {
				fmt.Fprintln(stdout, notes.Text)
				return 0
			}
		}
		fmt.Fprintf(stderr, "release notes: none for %s in this build\n", tag)
		return 1
	case len(args) == 2 && args[0] == "--since":
		newer, err := updater.NotesSince(all, args[1])
		if err != nil {
			fmt.Fprintf(stderr, "release notes: %v\n", err)
			return 2
		}
		if len(newer) == 0 {
			fmt.Fprintf(stderr, "release notes: none after %s in this build\n", args[1])
		}
		for index, notes := range newer {
			if index > 0 {
				fmt.Fprintln(stdout)
			}
			printNotes(stdout, notes)
		}
		return 0
	default:
		fmt.Fprintln(stderr, releaseNotesUsage)
		return 2
	}
}

func printNotes(stdout io.Writer, notes updater.Notes) {
	fmt.Fprintf(stdout, "## %s\n\n", notes.Version)
	if notes.Review == updater.ReviewSuggested {
		areas := make([]string, len(notes.Affects))
		for index, area := range notes.Affects {
			areas[index] = string(area)
		}
		fmt.Fprintf(stdout, "Review suggested: %s\n\n", strings.Join(areas, ", "))
	}
	fmt.Fprintln(stdout, notes.Text)
}
