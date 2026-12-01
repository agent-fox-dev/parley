package gitrepotest

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// Deleted is the content CommitOn gives a file to delete it, and
// Executable the prefix of a content that CommitOn writes, without it,
// with the mode 100755. Neither starts a file a test writes.
const (
	Deleted    = "\x00gitrepotest:deleted"
	Executable = "\x00gitrepotest:executable:"
)

// Committer is the fast-import committer line of every commit CommitOn
// writes: one date, so that the same commit written twice, in one
// repository or in two, has the same id. A test that writes its own
// fast-import stream uses it for the same reason.
const Committer = "committer T <t@example.invalid> 1700000000 +0000\n"

// CommitOn writes into the repository whose git directory is dir, in one
// run of git fast-import, a commit with the message msg, as given, on top
// of from (a commit id or a ref, such as a branch name), or a root commit
// for from "". The commit sets each file of files, at any path, to its
// content, deletes it for the content Deleted and writes it with the mode
// 100755 for a content with the prefix Executable; then it runs the
// fast-import file commands of more, such as "R old new", "deleteall" or
// "M 160000 <id> <path>" for a gitlink. CommitOn points the branch named
// branch at the commit, also when that rewrites the branch, or no ref for
// branch "", and returns the commit's id. Its committer, and its author,
// is T <t@example.invalid> at 1700000000 +0000.
func CommitOn(t testing.TB, dir, branch, from, msg string, files map[string]string, more ...string) string {
	t.Helper()
	return CommitAs(t, dir, branch, from, "", msg, files, more...)
}

// CommitAs is CommitOn with author, "Name <email> <unix time> <zone>", as
// the commit's author; "" makes the committer the author.
func CommitAs(t testing.TB, dir, branch, from, author, msg string, files map[string]string, more ...string) string {
	t.Helper()
	// fast-import commits on a branch; for no ref the reset at the end
	// leaves the scratch ref unwritten.
	const scratch = "refs/gitrepotest/commit-on"
	ref := scratch
	if branch != "" {
		ref = "refs/heads/" + branch
	}
	var s strings.Builder
	s.WriteString("commit " + ref + "\nmark :1\n")
	if author != "" {
		s.WriteString("author " + author + "\n")
	}
	s.WriteString(Committer + Data(msg))
	if from != "" {
		s.WriteString("from " + from + "\n")
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		content := files[path]
		if content == Deleted {
			s.WriteString("D " + path + "\n")
			continue
		}
		mode := "100644"
		if rest, ok := strings.CutPrefix(content, Executable); ok {
			mode, content = "100755", rest
		}
		s.WriteString("M " + mode + " inline " + path + "\n" + Data(content))
	}
	for _, cmd := range more {
		s.WriteString(cmd + "\n")
	}
	// get-mark answers the commit's id, which spares a git process to read
	// the branch.
	s.WriteString("\nget-mark :1\n")
	if branch == "" {
		s.WriteString("reset " + scratch + "\n\n")
	}
	id, err := Run(dir, s.String(), "fast-import", "--quiet", "--force")
	if err != nil {
		t.Fatal(err)
	}
	return id
}
