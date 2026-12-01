package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
)

type modelCheckProvider struct {
	agent.Provider
	err  error
	opts agent.RunOpts
}

func (p *modelCheckProvider) Run(_ context.Context, opts agent.RunOpts) (*agent.RunResult, error) {
	p.opts = opts
	if p.err != nil {
		return nil, p.err
	}
	return &agent.RunResult{Result: "ok"}, nil
}

func TestModelCheck(t *testing.T) {
	p := &modelCheckProvider{}
	if ok, detail := modelCheck(p, "claude-fable-5-2")(context.Background()); !ok || detail != "" {
		t.Errorf("healthy check = %v %q", ok, detail)
	}
	if p.opts.Model != "claude-fable-5-2" || p.opts.Permissions != agent.PermissionNone {
		t.Errorf("run opts = %+v", p.opts)
	}
	p.err = errors.New("claude failed: exit status 1: Claude Code 2.1.220 does not support this model")
	ok, detail := modelCheck(p, "claude-fable-5-2")(context.Background())
	if ok || !strings.Contains(detail, "does not support this model") {
		t.Errorf("failing check = %v %q", ok, detail)
	}
}
