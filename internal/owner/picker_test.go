package owner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/issuetracker"
)

func pickerFor(git GitLog, search Searcher, st SettingsStore) *Picker {
	cfg := testCfg()
	cfg.RelatedDays = 180
	return NewPicker(cfg, git, nil, search, st, func() time.Time { return testNow })
}

func gitReturning(cs []Commit, err error) GitLog {
	return func(context.Context, string, []string, time.Time) ([]Commit, error) { return cs, err }
}

func TestPick_FallsThroughInOrder(t *testing.T) {
	in := Input{RepoPath: "/r", Files: []string{"pkg/aggregate.py", "pkg/export.py"}, Title: "boom"}
	clearCode := commits("a-git@x.com", 3, day)
	clearCode = append(clearCode, commits("b-git@x.com", 1, 300*day)...)

	// code wins
	d := pickerFor(gitReturning(clearCode, nil), fakeSearch(nil), &fakeStore{}).Pick(context.Background(), in)
	if d.Method != MethodCode || d.Email != "a@x.com" {
		t.Fatalf("code: %+v", d)
	}
	if !strings.HasPrefix(d.Reason, "code ownership: ") || !strings.HasSuffix(d.Reason, "% of recent changes to aggregate.py, export.py") {
		t.Errorf("reason = %q", d.Reason)
	}

	// no code, related clear
	related := fakeSearch(map[string][]issuetracker.IssueSummary{
		"boom": {iss("INT-9", "c@x.com", day), iss("INT-1", "c@x.com", day), iss("INT-7", "c@x.com", day), iss("INT-5", "b@x.com", day)},
	})
	d = pickerFor(gitReturning(nil, nil), related, &fakeStore{}).Pick(context.Background(), in)
	if d.Method != MethodRelated || d.Email != "c@x.com" {
		t.Fatalf("related: %+v", d)
	}
	if d.Reason != "related issues: assignee on 3 of 4 similar tickets (INT-1, INT-7, INT-9)" {
		t.Errorf("reason = %q", d.Reason)
	}

	// neither
	st := &fakeStore{}
	d = pickerFor(gitReturning(nil, nil), fakeSearch(nil), st).Pick(context.Background(), in)
	if d.Method != MethodRoundRobin || d.Email != "a@x.com" || d.Reason != "round robin: no clear code or issue owner" {
		t.Fatalf("rr: %+v", d)
	}
}

func TestPick_GitErrorFallsThrough(t *testing.T) {
	in := Input{RepoPath: "/r", Files: []string{"a.py"}, Title: "t"}
	d := pickerFor(gitReturning(nil, errors.New("boom")), fakeSearch(nil), &fakeStore{}).Pick(context.Background(), in)
	if d.Method != MethodRoundRobin {
		t.Fatalf("got %+v", d)
	}
}

func TestPick_NoFilesSkipsCode(t *testing.T) {
	called := false
	git := func(context.Context, string, []string, time.Time) ([]Commit, error) { called = true; return nil, nil }
	d := pickerFor(git, nil, &fakeStore{}).Pick(context.Background(), Input{Title: "t"})
	if called || d.Method != MethodRoundRobin {
		t.Fatalf("called=%v %+v", called, d)
	}
}

func TestPick_EmptyRoster(t *testing.T) {
	p := NewPicker(testCfg(), nil, nil, nil, &fakeStore{}, func() time.Time { return testNow })
	p.cfg.Roster = nil
	d := p.Pick(context.Background(), Input{})
	if d.Method != MethodNone || d.Reason != "no active roster member" || d.Email != "" {
		t.Fatalf("got %+v", d)
	}
}

// slowStore is a concurrency-safe SettingsStore whose reads are slow, so
// two unsynchronised read-modify-writes would both read the same cursor.
type slowStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *slowStore) GetSetting(k string) (string, error) {
	s.mu.Lock()
	v := s.m[k]
	s.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	return v, nil
}

func (s *slowStore) SetSetting(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]string{}
	}
	s.m[k] = v
	return nil
}

func TestPicker_ConcurrentRoundRobinDistinct(t *testing.T) {
	cfg := config.OwnersConfig{Roster: []config.RosterMember{{Email: "a@x.com"}, {Email: "b@x.com"}}}
	p := NewPicker(cfg, nil, nil, nil, &slowStore{}, func() time.Time { return testNow })
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = p.Pick(context.Background(), Input{Title: "t"}).Email
		}()
	}
	wg.Wait()
	if got[0] == got[1] || got[0] == "" || got[1] == "" {
		t.Errorf("concurrent picks = %v, want two distinct members", got)
	}
}
