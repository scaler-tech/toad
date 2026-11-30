package owner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func gitIn(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestExecGitLog(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, nil, "init", "-q")
	f := filepath.Join(dir, "f.txt")
	for i, a := range []struct{ name, email, subject string }{
		{"Alice", "alice@x.com", "first change"},
		{"Bob", "bob@x.com", "second | change (INT-1)"},
	} {
		if err := os.WriteFile(f, []byte{byte('a' + i)}, 0o644); err != nil {
			t.Fatal(err)
		}
		env := []string{"GIT_AUTHOR_NAME=" + a.name, "GIT_AUTHOR_EMAIL=" + a.email, "GIT_COMMITTER_NAME=" + a.name, "GIT_COMMITTER_EMAIL=" + a.email}
		gitIn(t, dir, env, "add", "f.txt")
		gitIn(t, dir, env, "-c", "commit.gpgsign=false", "commit", "-q", "-m", a.subject)
	}
	got, err := ExecGitLog(context.Background(), dir, []string{"f.txt"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d commits", len(got))
	}
	if got[0].AuthorEmail != "bob@x.com" || got[0].AuthorName != "Bob" || got[0].Subject != "second | change (INT-1)" {
		t.Fatalf("bad first: %+v", got[0])
	}
	if got[1].AuthorEmail != "alice@x.com" || got[1].Subject != "first change" {
		t.Fatalf("bad second: %+v", got[1])
	}
	if time.Since(got[0].When) > time.Hour || got[0].When.IsZero() {
		t.Fatalf("bad time %v", got[0].When)
	}
}

func TestExecGitLog_NoFiles(t *testing.T) {
	got, err := ExecGitLog(context.Background(), "/nonexistent", nil, time.Now())
	if got != nil || err != nil {
		t.Fatalf("got %v %v", got, err)
	}
}
