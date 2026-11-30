package owner

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/config"
)

var testNow = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

func testCfg() config.OwnersConfig {
	return config.OwnersConfig{
		Roster: []config.RosterMember{
			{Email: "a@x.com", Git: []string{"a-git@x.com", "Alice"}},
			{Email: "b@x.com", Git: []string{"b-git@x.com"}},
			{Email: "c@x.com", Git: []string{"c-git@x.com"}},
		},
		BotAuthors:   []string{"renovate[bot]", "dependabot@x.com"},
		HistoryDays:  365,
		HalfLifeDays: 90,
		ClearShare:   0.5,
		MinWeight:    1.0,
	}
}

func commits(email string, n int, age time.Duration) []Commit {
	out := make([]Commit, n)
	for i := range out {
		out[i] = Commit{AuthorEmail: email, AuthorName: "n", Subject: "s", When: testNow.Add(-age)}
	}
	return out
}

func noLookup(context.Context, string) (string, error) { return "", nil }

func TestCodeOwner_ClearMajority(t *testing.T) {
	cs := append(commits("a-git@x.com", 3, 24*time.Hour), commits("b-git@x.com", 1, 24*time.Hour)...)
	email, share, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup)
	if !ok || email != "a@x.com" || math.Abs(share-0.75) > 1e-6 {
		t.Fatalf("got %q %v %v", email, share, ok)
	}
}

func TestCodeOwner_DecayFavorsRecent(t *testing.T) {
	cs := append(commits("a-git@x.com", 4, 300*24*time.Hour), commits("b-git@x.com", 1, 0)...)
	email, share, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup)
	if !ok || email != "b@x.com" || math.Abs(share-0.716) > 0.01 {
		t.Fatalf("got %q %v %v", email, share, ok)
	}
}

func TestCodeOwner_NoClearShare(t *testing.T) {
	cs := append(commits("a-git@x.com", 9, 0), commits("b-git@x.com", 8, 0)...)
	cs = append(cs, commits("c-git@x.com", 3, 0)...)
	if _, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup); ok {
		t.Fatal("expected no owner")
	}
}

func TestCodeOwner_BelowMinWeight(t *testing.T) {
	cs := commits("a-git@x.com", 1, 360*24*time.Hour)
	if _, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup); ok {
		t.Fatal("expected no owner")
	}
}

func TestCodeOwner_OlderThanHistoryIgnored(t *testing.T) {
	cs := commits("a-git@x.com", 5, 400*24*time.Hour)
	if _, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup); ok {
		t.Fatal("expected no owner")
	}
}

func TestCodeOwner_BotCommitCreditedToIssueAssignee(t *testing.T) {
	var cs []Commit
	for i := 0; i < 3; i++ {
		cs = append(cs, Commit{AuthorEmail: "Hergen.Dillema+toad@gmail.com", AuthorName: "scaler-toad",
			Subject: "fix(x): y (INT-2542) (#14536)", When: testNow})
	}
	calls := 0
	lookup := func(_ context.Context, id string) (string, error) {
		calls++
		if id != "INT-2542" {
			t.Fatalf("id %q", id)
		}
		return "A@x.com", nil
	}
	email, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, lookup)
	if !ok || email != "a@x.com" {
		t.Fatalf("got %q %v", email, ok)
	}
	if calls != 1 {
		t.Fatalf("lookup calls = %d, want 1 (cached)", calls)
	}
}

func TestCodeOwner_BotLookupFailuresDropped(t *testing.T) {
	cs := []Commit{
		{AuthorEmail: "x@y.com", AuthorName: "foo[bot]", Subject: "a (INT-1)", When: testNow},
		{AuthorEmail: "x@y.com", AuthorName: "foo[bot]", Subject: "b (INT-2)", When: testNow},
		{AuthorEmail: "x@y.com", AuthorName: "foo[bot]", Subject: "c (INT-3)", When: testNow},
	}
	lookup := func(_ context.Context, id string) (string, error) {
		switch id {
		case "INT-1":
			return "", errors.New("boom")
		case "INT-2":
			return "gone@x.com", nil
		}
		return "", nil
	}
	if _, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, lookup); ok {
		t.Fatal("expected all dropped")
	}
}

func TestCodeOwner_BotWithoutIssueRefDropped(t *testing.T) {
	cs := commits("renovate@x.com", 5, 0)
	for i := range cs {
		cs[i].AuthorName = "renovate[bot]"
		cs[i].Subject = "chore(deps): bump foo"
	}
	if _, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup); ok {
		t.Fatal("expected no owner")
	}
}

func TestCodeOwner_NonRosterAuthorDropped(t *testing.T) {
	cs := append(commits("gone@x.com", 10, 0), commits("b-git@x.com", 2, 0)...)
	email, share, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup)
	if !ok || email != "b@x.com" || math.Abs(share-1) > 1e-9 {
		t.Fatalf("got %q %v %v", email, share, ok)
	}
}

func TestCodeOwner_InactiveNeverMatches(t *testing.T) {
	cfg := testCfg()
	f := false
	cfg.Roster[0].Active = &f
	cs := append(commits("a-git@x.com", 10, 0), commits("b-git@x.com", 2, 0)...)
	email, _, ok := codeOwner(context.Background(), cs, cfg, testNow, noLookup)
	if !ok || email != "b@x.com" {
		t.Fatalf("got %q %v", email, ok)
	}
}

func TestCodeOwner_MatchByNameCaseInsensitive(t *testing.T) {
	cs := []Commit{{AuthorEmail: "other@x.com", AuthorName: "ALICE", Subject: "s", When: testNow}, {AuthorEmail: "other@x.com", AuthorName: "alice", Subject: "s", When: testNow}}
	email, _, ok := codeOwner(context.Background(), cs, testCfg(), testNow, noLookup)
	if !ok || email != "a@x.com" {
		t.Fatalf("got %q %v", email, ok)
	}
}

// TestCodeOwner_BotCommitSkipsNonIssueIDs: "UTF-8" matches the Linear-id
// shape but resolves to nobody; the bot commit is still credited via the
// real issue id later in the subject.
func TestCodeOwner_BotCommitSkipsNonIssueIDs(t *testing.T) {
	var cs []Commit
	for i := 0; i < 2; i++ {
		cs = append(cs, Commit{AuthorEmail: "x@y.com", AuthorName: "renovate[bot]",
			Subject: "fix UTF-8 handling (INT-2542)", When: testNow})
	}
	cs = append(cs, Commit{AuthorEmail: "x@y.com", AuthorName: "renovate[bot]",
		Subject: "bump ISO-9001 lib (INT-7)", When: testNow})
	calls := map[string]int{}
	lookup := func(_ context.Context, id string) (string, error) {
		calls[id]++
		switch id {
		case "INT-2542":
			return "a@x.com", nil
		case "ISO-9001":
			return "stranger@elsewhere.com", nil // resolves, but not on the roster
		case "INT-7":
			return "a-git@x.com", nil
		}
		return "", errors.New("not found")
	}
	email, share, ok := codeOwner(context.Background(), cs, testCfg(), testNow, lookup)
	if !ok || email != "a@x.com" || share != 1 {
		t.Fatalf("got %q %v %v, want a@x.com credited for all 3 bot commits", email, share, ok)
	}
	if calls["UTF-8"] != 1 || calls["INT-2542"] != 1 {
		t.Errorf("lookup calls = %v, want each id looked up once (cached)", calls)
	}
}
