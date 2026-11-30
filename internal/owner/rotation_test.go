package owner

import (
	"testing"

	"github.com/scaler-tech/toad/internal/config"
)

type fakeStore struct{ m map[string]string }

func (f *fakeStore) GetSetting(k string) (string, error) { return f.m[k], nil }
func (f *fakeStore) SetSetting(k, v string) error {
	if f.m == nil {
		f.m = map[string]string{}
	}
	f.m[k] = v
	return nil
}

func rosterABC() []config.RosterMember {
	off := false
	return []config.RosterMember{{Email: "a@x.com"}, {Email: "b@x.com", Active: &off}, {Email: "c@x.com"}}
}

func TestRotation_CyclesActiveOnly(t *testing.T) {
	st := &fakeStore{}
	for i, want := range []string{"a@x.com", "c@x.com", "a@x.com"} {
		got, err := nextInRotation(st, rosterABC())
		if err != nil || got != want {
			t.Fatalf("step %d: got %q %v, want %q", i, got, err, want)
		}
		if st.m["incident_rr_cursor"] != want {
			t.Fatalf("cursor = %q", st.m["incident_rr_cursor"])
		}
	}
}

func TestRotation_CursorMemberRemoved(t *testing.T) {
	st := &fakeStore{m: map[string]string{"incident_rr_cursor": "gone@x.com"}}
	got, err := nextInRotation(st, rosterABC())
	if err != nil || got != "a@x.com" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestRotation_NoActive(t *testing.T) {
	got, err := nextInRotation(&fakeStore{}, nil)
	if err != nil || got != "" {
		t.Fatalf("got %q %v", got, err)
	}
}
