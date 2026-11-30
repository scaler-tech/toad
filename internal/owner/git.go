package owner

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ExecGitLog lists non-merge commits touching files since the given time.
func ExecGitLog(ctx context.Context, repoPath string, files []string, since time.Time) ([]Commit, error) {
	if len(files) == 0 {
		return nil, nil
	}
	args := []string{"-C", repoPath, "log", "--since=" + since.Format(time.RFC3339), "--no-merges",
		"--format=%ae%x1f%an%x1f%at%x1f%s", "--"}
	args = append(args, files...)
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	var commits []Commit
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\x1f", 4)
		if len(f) != 4 {
			continue
		}
		secs, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			continue
		}
		commits = append(commits, Commit{AuthorEmail: f[0], AuthorName: f[1], When: time.Unix(secs, 0), Subject: f[3]})
	}
	return commits, nil
}
