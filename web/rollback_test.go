package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The history's "Roll back" label, run in Node where it is installed (CI has it).
func TestRollsBack(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run the UI's code with")
	}
	src, err := fs.ReadFile(FS(), "rollback.js")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"rollback.mjs": string(src), "run.mjs": `import { rollsBack } from "./rollback.mjs";
const [runs, commits] = process.argv.slice(2).map(s => s.split(" ").filter(Boolean));
const list = runs.map(c => (c === "-" ? {} : { commit: c }));
const back = rollsBack(list, commits.length ? commits.map(id => ({ id })) : null);
console.log(runs.filter((_, i) => back(list[i])).join(" "));
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Commits are letters in the order they were made; "-" is a run that has none.
	for _, c := range []struct{ name, runs, commits, back string }{
		{"the second deploy, by hand", "B A", "", "A"},
		{"a commit list from before the last push", "B A", "A", "A"},
		{"the same version twice", "B B A", "B A", "A"},
		{"nothing to go back to", "A A", "A", ""},
		{"after a roll back, newer versions are not a step back", "A C B A", "", ""},
		{"after a roll back halfway", "B C B A", "", "A"},
		{"after a roll back, with an old commit list", "A B A", "A", ""},
		{"an older commit that was never deployed here", "A E D", "E D C B A", ""},
		{"a run that failed before its checkout", "- B A", "", "A"},
		{"no commit known", "- -", "", ""},
	} {
		out, err := exec.Command(node, filepath.Join(dir, "run.mjs"), c.runs, c.commits).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.back {
			t.Errorf("%s: runs %q, commits %q: roll back on %q, want %q (%v)", c.name, c.runs, c.commits, got, c.back, err)
		}
	}
}
