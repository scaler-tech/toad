package owner

import (
	"context"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/issuetracker"
)

func fakeSearch(results map[string][]issuetracker.IssueSummary) Searcher {
	return func(_ context.Context, term string, _ int) ([]issuetracker.IssueSummary, error) {
		return results[term], nil
	}
}

func iss(id, email string, age time.Duration) issuetracker.IssueSummary {
	return issuetracker.IssueSummary{Identifier: id, AssigneeEmail: email, UpdatedAt: testNow.Add(-age)}
}

func relCfg() config.OwnersConfig {
	c := testCfg()
	c.RelatedDays = 180
	return c
}

const day = 24 * time.Hour

func TestRelatedOwner_ClearMajority(t *testing.T) {
	s := fakeSearch(map[string][]issuetracker.IssueSummary{
		"title": {iss("INT-1", "a@x.com", day), iss("INT-2", "a@x.com", day), iss("INT-3", "b@x.com", day)},
	})
	email, n, ok := relatedOwner(context.Background(), []string{"title"}, s, relCfg(), testNow)
	if !ok || email != "a@x.com" || n != 2 {
		t.Fatalf("got %q %d %v", email, n, ok)
	}
}

func TestRelatedOwner_SingleMatchNotClear(t *testing.T) {
	s := fakeSearch(map[string][]issuetracker.IssueSummary{"t": {iss("INT-1", "a@x.com", day)}})
	if _, _, ok := relatedOwner(context.Background(), []string{"t"}, s, relCfg(), testNow); ok {
		t.Fatal("single match must not be clear")
	}
}

func TestRelatedOwner_OldIssuesIgnored(t *testing.T) {
	s := fakeSearch(map[string][]issuetracker.IssueSummary{
		"t": {iss("INT-1", "a@x.com", 400*day), iss("INT-2", "a@x.com", 400*day), iss("INT-3", "a@x.com", day)},
	})
	if _, _, ok := relatedOwner(context.Background(), []string{"t"}, s, relCfg(), testNow); ok {
		t.Fatal("old issues must be ignored")
	}
}

func TestRelatedOwner_DedupAcrossTerms(t *testing.T) {
	s := fakeSearch(map[string][]issuetracker.IssueSummary{
		"x": {iss("INT-1", "a@x.com", day)},
		"y": {iss("INT-1", "a@x.com", day)},
	})
	if _, _, ok := relatedOwner(context.Background(), []string{"x", "y"}, s, relCfg(), testNow); ok {
		t.Fatal("same issue under two terms counts once")
	}
}

func TestRelatedOwner_NonRosterIgnored(t *testing.T) {
	s := fakeSearch(map[string][]issuetracker.IssueSummary{
		"t": {iss("INT-1", "z@x.com", day), iss("INT-2", "z@x.com", day)},
	})
	if _, _, ok := relatedOwner(context.Background(), []string{"t"}, s, relCfg(), testNow); ok {
		t.Fatal("non-roster assignee must be ignored")
	}
}
