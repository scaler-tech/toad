package sentryassign

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func fakeSentry(t *testing.T, puts *[]string, memberCalls *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/0/organizations/acme/members/":
			atomic.AddInt32(memberCalls, 1)
			q := r.URL.Query().Get("query")
			if q == "email:dejan@example.com" {
				w.Write([]byte(`[{"email":"Dejan@example.com","user":{"id":"42"}}]`))
				return
			}
			w.Write([]byte(`[]`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/0/organizations/acme/issues/"):
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			*puts = append(*puts, r.URL.Path+" "+body["assignedTo"])
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestAssign_ResolvesMemberAndAssigns(t *testing.T) {
	var puts []string
	var memberCalls int32
	srv := fakeSentry(t, &puts, &memberCalls)
	defer srv.Close()
	c := New(srv.URL, "acme", "tok")

	for _, id := range []string{"7876597922", "SCALER-PLATFORM-2MP"} {
		if err := c.Assign(context.Background(), id, "DEJAN@example.com"); err != nil {
			t.Fatalf("Assign(%s): %v", id, err)
		}
	}
	want := []string{
		"/api/0/organizations/acme/issues/7876597922/ user:42",
		"/api/0/organizations/acme/issues/SCALER-PLATFORM-2MP/ user:42",
	}
	if len(puts) != 2 || puts[0] != want[0] || puts[1] != want[1] {
		t.Errorf("puts = %q, want %q", puts, want)
	}
	if memberCalls != 1 {
		t.Errorf("member lookups = %d, want 1 (cached)", memberCalls)
	}
}

func TestAssign_NotMember(t *testing.T) {
	var puts []string
	var memberCalls int32
	srv := fakeSentry(t, &puts, &memberCalls)
	defer srv.Close()
	c := New(srv.URL, "acme", "tok")
	for range 2 {
		if err := c.Assign(context.Background(), "1", "nobody@example.com"); !errors.Is(err, ErrNotMember) {
			t.Fatalf("err = %v, want ErrNotMember", err)
		}
	}
	if len(puts) != 0 || memberCalls != 1 {
		t.Errorf("puts = %v, member lookups = %d; want none and 1 (miss cached)", puts, memberCalls)
	}
}

func TestAssign_HTTPErrorSurfaces(t *testing.T) {
	var puts []string
	var memberCalls int32
	srv := fakeSentry(t, &puts, &memberCalls)
	defer srv.Close()
	c := New(srv.URL, "acme", "wrong")
	err := c.Assign(context.Background(), "1", "dejan@example.com")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("err = %v, want HTTP 401", err)
	}
}

func TestIssueID_ResolvesShortIDOnceAndPassesNumeric(t *testing.T) {
	var gets int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/0/organizations/acme/issues/SCALER-PLATFORM-21R/" {
			atomic.AddInt32(&gets, 1)
			w.Write([]byte(`{"id":"7221687001","shortId":"SCALER-PLATFORM-21R"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := New(srv.URL, "acme", "tok")

	for i := 0; i < 2; i++ {
		id, err := c.IssueID(context.Background(), "SCALER-PLATFORM-21R")
		if err != nil || id != "7221687001" {
			t.Fatalf("IssueID = %q, %v", id, err)
		}
	}
	if gets != 1 {
		t.Errorf("GETs = %d, want 1 (cached)", gets)
	}
	if id, err := c.IssueID(context.Background(), "7400588073"); err != nil || id != "7400588073" {
		t.Errorf("numeric = %q, %v", id, err)
	}
	if _, err := c.IssueID(context.Background(), "NOPE-1"); err == nil {
		t.Error("unknown issue must error")
	}
}
