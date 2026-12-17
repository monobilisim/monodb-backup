package backup

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A rotated backup reuses its name every week; the new dump must replace the old
// archive rather than be added to it.
func TestSevenZipReplacesArchiveFromEarlierRun(t *testing.T) {
	if _, err := exec.LookPath("7z"); err != nil {
		t.Skip("7z not installed")
	}
	path := filepath.Join(t.TempDir(), "app-Mon.sql.7z")

	for _, dump := range []string{"last week's dump", "this week's dump"} {
		cmd, err := newSevenZipCmd(path, "-mhe=on", "-psecret")
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = strings.NewReader(dump)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("7z failed: %v\n%s", err, out)
		}
	}

	out, err := exec.Command("7z", "l", "-slt", "-psecret", path).CombinedOutput()
	if err != nil {
		t.Fatalf("7z l failed: %v\n%s", err, out)
	}
	// -slt prints a "Path = " line for the archive itself and one for each entry.
	if entries := strings.Count(string(out), "\nPath = ") - 1; entries != 1 {
		t.Fatalf("archive holds %d entries, want 1:\n%s", entries, out)
	}
	content, err := exec.Command("7z", "e", "-so", "-psecret", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "this week's dump" {
		t.Fatalf("archive holds %q, want this week's dump", content)
	}
}
