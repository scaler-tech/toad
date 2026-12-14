// Package sentryassign sets a Sentry issue's assignee to an org member found
// by email. Toad uses it to give the Sentry issue behind an incident ticket
// the same owner as the ticket. It is the only Sentry write toad makes.
package sentryassign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultURL is the Sentry base URL when none is configured.
const DefaultURL = "https://sentry.io"

// ErrNotMember means no org member has the email, so nothing was assigned.
var ErrNotMember = errors.New("no Sentry member with this email")

// Client assigns Sentry issues. Safe for concurrent use.
type Client struct {
	baseURL string
	org     string
	token   string
	http    *http.Client

	mu     sync.Mutex
	users  map[string]string // lowercased email -> Sentry user id ("" = not a member)
	issues map[string]string // short id -> numeric issue id
}

// New builds a client for org at baseURL ("" = DefaultURL).
func New(baseURL, org, token string) *Client {
	if baseURL == "" {
		baseURL = DefaultURL
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		org:     org,
		token:   token,
		http:    &http.Client{Timeout: 15 * time.Second},
		users:   map[string]string{},
		issues:  map[string]string{},
	}
}

// Assign sets issueID's assignee to the org member with email. issueID is a
// numeric issue id or a short id (e.g. "SCALER-PLATFORM-2MP").
func (c *Client) Assign(ctx context.Context, issueID, email string) error {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(email) == "" {
		return errors.New("sentry assign: issue id and email are required")
	}
	userID, err := c.userID(ctx, email)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"assignedTo": "user:" + userID})
	path := fmt.Sprintf("/api/0/organizations/%s/issues/%s/", url.PathEscape(c.org), url.PathEscape(issueID))
	_, err = c.do(ctx, http.MethodPut, path, body)
	return err
}

// IssueID returns the numeric issue id for ref, a short id (e.g.
// "SCALER-PLATFORM-21R") or a numeric id, which is returned as is. Hits are
// cached for the process lifetime. It is a read (the token's event:write
// scope covers it).
func (c *Client) IssueID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("sentry issue id: empty ref")
	}
	if isNumeric(ref) {
		return ref, nil
	}
	c.mu.Lock()
	id, ok := c.issues[ref]
	c.mu.Unlock()
	if ok {
		return id, nil
	}
	path := fmt.Sprintf("/api/0/organizations/%s/issues/%s/", url.PathEscape(c.org), url.PathEscape(ref))
	data, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	var issue struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &issue); err != nil {
		return "", fmt.Errorf("sentry issue %s: %w", ref, err)
	}
	if !isNumeric(issue.ID) {
		return "", fmt.Errorf("sentry issue %s: no numeric id in response", ref)
	}
	c.mu.Lock()
	c.issues[ref] = issue.ID
	c.mu.Unlock()
	return issue.ID, nil
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// userID resolves email to a Sentry user id via the org member list, cached
// (including misses) for the process lifetime.
func (c *Client) userID(ctx context.Context, email string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(email))
	c.mu.Lock()
	id, cached := c.users[key]
	c.mu.Unlock()
	if !cached {
		path := fmt.Sprintf("/api/0/organizations/%s/members/?query=%s",
			url.PathEscape(c.org), url.QueryEscape("email:"+key))
		data, err := c.do(ctx, http.MethodGet, path, nil)
		if err != nil {
			return "", err
		}
		var members []struct {
			Email string `json:"email"`
			User  *struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if err := json.Unmarshal(data, &members); err != nil {
			return "", fmt.Errorf("sentry members: %w", err)
		}
		for _, m := range members {
			if strings.EqualFold(m.Email, key) && m.User != nil && m.User.ID != "" {
				id = m.User.ID
				break
			}
		}
		c.mu.Lock()
		c.users[key] = id
		c.mu.Unlock()
	}
	if id == "" {
		return "", ErrNotMember
	}
	return id, nil
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sentry %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(data))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return nil, fmt.Errorf("sentry %s %s: HTTP %d: %s", method, path, resp.StatusCode, detail)
	}
	return data, nil
}
