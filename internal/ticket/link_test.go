package ticket

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
)

func TestLink_IndexesNewKeyAndComments(t *testing.T) {
	tracker := &fakeTracker{status: &issuetracker.IssueStatus{State: "Todo"}}
	store := newFakeStore()
	e := New(tracker, store, config.TicketConfig{}, fixedPermalink("https://slack.example.com/p2"))
	target := seedIndex(t, store, "TOAD-3") // key sentry:42

	f := investigation.Findings{SentryIssueIDs: []string{"77"}, Title: "Same DNS failure, terminate path"}
	res, err := e.Link(context.Background(), target, "sentry:77", "SCALER-PLATFORM-21R", f, "C1", "2.0", "inv-2", SourceIncident)
	if err != nil {
		t.Fatalf("Link() error = %v", err)
	}
	if !res.AlreadyExisted || res.Ref.ID != "TOAD-3" {
		t.Errorf("result = %+v, want AlreadyExisted TOAD-3", res)
	}
	linked, _ := store.GetTicketIndex("sentry:77")
	if linked == nil || linked.IssueID != "TOAD-3" || linked.InvestigationID != "inv-2" {
		t.Errorf("new key row = %+v, want it pointing at TOAD-3", linked)
	}
	if len(tracker.commentCalls) != 1 {
		t.Fatalf("comments = %d, want 1", len(tracker.commentCalls))
	}
	body := tracker.commentCalls[0].body
	for _, want := range []string{"Sentry issue 77", "SCALER-PLATFORM-21R", "https://slack.example.com/p2"} {
		if !strings.Contains(body, want) {
			t.Errorf("comment missing %q:\n%s", want, body)
		}
	}
}

func TestLink_DelegatedSkipsCommentStillIndexes(t *testing.T) {
	tracker := &fakeTracker{status: &issuetracker.IssueStatus{State: "Todo", DelegateName: "Biome"}}
	store := newFakeStore()
	e := New(tracker, store, config.TicketConfig{}, nil)
	target := seedIndex(t, store, "TOAD-3")

	if _, err := e.Link(context.Background(), target, "sentry:77", "X-1", investigation.Findings{}, "C1", "2.0", "", SourceIncident); err != nil {
		t.Fatalf("Link() error = %v", err)
	}
	if len(tracker.commentCalls) != 0 {
		t.Errorf("comments = %d, want 0 on a delegated ticket", len(tracker.commentCalls))
	}
	if row, _ := store.GetTicketIndex("sentry:77"); row == nil || row.IssueID != "TOAD-3" {
		t.Errorf("new key row = %+v", row)
	}
}

func TestLink_CompletedTicketIsNotOpen(t *testing.T) {
	tracker := &fakeTracker{status: &issuetracker.IssueStatus{State: "Done", StateType: "completed"}}
	store := newFakeStore()
	e := New(tracker, store, config.TicketConfig{}, nil)
	target := seedIndex(t, store, "TOAD-3")

	_, err := e.Link(context.Background(), target, "sentry:77", "X-1", investigation.Findings{}, "C1", "2.0", "", SourceIncident)
	if !errors.Is(err, ErrNotOpen) {
		t.Fatalf("err = %v, want ErrNotOpen", err)
	}
	if row, _ := store.GetTicketIndex("sentry:77"); row != nil {
		t.Errorf("completed target must not be linked: %+v", row)
	}
}

func TestLink_SameKeyRefused(t *testing.T) {
	e := New(&fakeTracker{}, newFakeStore(), config.TicketConfig{}, nil)
	target := seedIndex(t, e.store.(*fakeStore), "TOAD-3")
	if _, err := e.Link(context.Background(), target, "sentry:42", "X-1", investigation.Findings{}, "C1", "2.0", "", SourceIncident); err == nil {
		t.Error("linking a key to itself must error")
	}
}
