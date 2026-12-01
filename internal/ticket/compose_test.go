package ticket

import (
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/investigation"
)

func TestComposeBody_Golden(t *testing.T) {
	f := investigation.Findings{
		Feasible:  true,
		Title:     "Export aggregation crashes on empty account",
		Problem:   "Billing export fails for accounts with zero line items.",
		RootCause: "The aggregator divides by the line-item count without a zero guard.",
		Evidence: []investigation.Evidence{
			{Kind: "file", Ref: "billing/export/aggregate.py:118", Note: "division with no zero-check"},
			{Kind: "commit", Ref: "a41c9f2", Note: "introduced the aggregation path"},
		},
		Scope:              []string{"Guard the aggregator against zero line items", "Add a regression test"},
		AcceptanceCriteria: []string{"Empty-account export no longer 500s", "Regression test covers the zero case"},
		Confidence:         0.92,
		SentryIssueIDs:     []string{"BILLING-2291"},
		Repo:               "billing-api",
	}

	got := ComposeBody(f, "https://slack.example.com/archives/C123/p172250000", "inv-42")

	want := "**Repo:** billing-api\n\n" +
		"## Problem\n\n" +
		"Billing export fails for accounts with zero line items.\n\n" +
		"## Root cause (hypothesis)\n\n" +
		"The aggregator divides by the line-item count without a zero guard.\n\n" +
		"- `billing/export/aggregate.py:118` — division with no zero-check\n" +
		"- `commit:a41c9f2` — introduced the aggregation path\n\n" +
		"## Scope\n\n" +
		"- Guard the aggregator against zero line items\n" +
		"- Add a regression test\n\n" +
		"## Acceptance criteria\n\n" +
		"- [ ] Empty-account export no longer 500s\n" +
		"- [ ] Regression test covers the zero case\n\n" +
		"---\n" +
		"https://slack.example.com/archives/C123/p172250000\n" +
		"sentry:BILLING-2291\n" +
		"toad:investigation inv-42"

	if got != want {
		t.Errorf("ComposeBody() mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestComposeBody_OmitsEmptySections(t *testing.T) {
	f := investigation.Findings{
		Problem:   "Something broke.",
		RootCause: "Unknown yet.",
	}

	got := ComposeBody(f, "", "inv-1")

	want := "## Problem\n\n" +
		"Something broke.\n\n" +
		"## Root cause (hypothesis)\n\n" +
		"Unknown yet.\n\n" +
		"---\n" +
		"toad:investigation inv-1"

	if got != want {
		t.Errorf("ComposeBody() mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}

	for _, unwanted := range []string{"## Scope", "## Non-goals", "## Acceptance criteria", "**Repo:**"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("expected %q section to be omitted, got:\n%s", unwanted, got)
		}
	}
}

func TestComposeBody_ProposedSolutionImpactOwner(t *testing.T) {
	f := investigation.Findings{
		Problem:          "Checkout throws a TypeError.",
		RootCause:        "cart.total is likely undefined for guest carts.",
		ProposedSolution: "Default cart.total to 0 in checkout/cart.ts.",
		Impact:           "About 40 users and 120 events in the last hour.",
		OwnerNote:        "Jane Doe — last changed checkout/cart.ts.",
		PreviousIssueURL: "https://linear.app/toad/issue/TOAD-3",
		Scope:            []string{"Guard cart.total"},
	}

	got := ComposeBody(f, "", "inv-9")

	want := "## Problem\n\n" +
		"Checkout throws a TypeError.\n\n" +
		"Regression of https://linear.app/toad/issue/TOAD-3.\n\n" +
		"## Root cause (hypothesis)\n\n" +
		"cart.total is likely undefined for guest carts.\n\n" +
		"## Proposed solution\n\n" +
		"Default cart.total to 0 in checkout/cart.ts.\n\n" +
		"## Impact\n\n" +
		"About 40 users and 120 events in the last hour.\n\n" +
		"## Owner\n\n" +
		"Jane Doe — last changed checkout/cart.ts.\n\n" +
		"## Scope\n\n" +
		"- Guard cart.total\n\n" +
		"---\n" +
		"toad:investigation inv-9"

	if got != want {
		t.Errorf("ComposeBody() mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestComposeBody_UnavailableSourcesLine(t *testing.T) {
	f := investigation.Findings{
		Problem:            "Checkout throws a TypeError.",
		UnavailableSources: []string{"metabase", "posthog"},
	}

	got := ComposeBody(f, "", "inv-9")

	want := "## Problem\n\n" +
		"Checkout throws a TypeError.\n\n" +
		"_Data sources unavailable during this investigation: metabase, posthog._\n\n" +
		"---\n" +
		"toad:investigation inv-9"
	if got != want {
		t.Errorf("ComposeBody() mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestComposeBody_AgentNotesBlock(t *testing.T) {
	f := investigation.Findings{
		Problem:          "Checkout throws a TypeError.",
		ProposedSolution: "1. Default cart.total to 0.\n2. Add a guest-cart test.",
		Evidence: []investigation.Evidence{
			{Kind: "file", Ref: "checkout/cart.ts:42", Note: "reads total without a guard"},
			{Kind: "sentry", Ref: "WEB-12", Note: "stack trace"},
			{Kind: "file", Ref: "checkout/cart_test.ts:10"},
		},
	}

	got := ComposeBody(f, "", "inv-9")

	wantBlock := "+++ Agent notes\n\n" +
		"Evidence files:\n" +
		"- `checkout/cart.ts:42` — reads total without a guard\n" +
		"- `checkout/cart_test.ts:10`\n\n" +
		"Proposed solution steps:\n" +
		"1. Default cart.total to 0.\n2. Add a guest-cart test.\n\n" +
		"+++"
	if !strings.HasSuffix(got, wantBlock) {
		t.Errorf("ComposeBody() missing agent notes block\n--- got ---\n%s\n--- want block ---\n%s", got, wantBlock)
	}
	if strings.Contains(got, "+++ Agent notes\n\nEvidence files:\n- `sentry") {
		t.Error("agent notes must list only file evidence refs")
	}
	if !strings.Contains(got, "---\ntoad:investigation inv-9\n\n+++ Agent notes") {
		t.Errorf("agent notes block must come at the very end, after the footer, got:\n%s", got)
	}
}

func TestComposeBody_NoAgentNotesWithoutFileEvidence(t *testing.T) {
	f := investigation.Findings{
		Problem:          "Checkout throws a TypeError.",
		ProposedSolution: "Default cart.total to 0.",
		Evidence:         []investigation.Evidence{{Kind: "sentry", Ref: "WEB-12"}},
	}
	if got := ComposeBody(f, "", ""); strings.Contains(got, "+++") {
		t.Errorf("no agent notes block expected without file evidence, got:\n%s", got)
	}
}

func TestComposeBody_BiomeAndInvestigationSections(t *testing.T) {
	f := investigation.Findings{
		Problem:    "p",
		OwnerNote:  "a@b.c — code ownership",
		Delegation: &investigation.DelegationNote{Agent: "Biome", Reasons: []string{"r1", "r2"}},
		Blockers:   []string{"b1"},
		Trace: &investigation.Trace{
			Sources:    []investigation.SourceUsage{{Name: "code", Calls: 3, Tools: []string{"Read", "Grep"}}},
			ToolCalls:  3,
			DurationMS: 30000,
		},
	}
	got := ComposeBody(f, "", "")
	want := "## Owner\n\na@b.c — code ownership\n\n" +
		"## Biome\n\nNot delegated. Reasons:\n- r1\n- r2\n\n" +
		"## Open questions for the owner\n\n- b1\n\n" +
		"## How toad investigated\n\n" + f.Trace.Summary() + "\n- code: 3 calls — tools: Read, Grep"
	if !strings.Contains(got, want) {
		t.Errorf("body:\n%s\nwant contains:\n%s", got, want)
	}
	f.Delegation = &investigation.DelegationNote{Delegated: true, Agent: "Biome"}
	if got := ComposeBody(f, "", ""); !strings.Contains(got, "## Biome\n\nDelegated to Biome. It will open a PR.\n") {
		t.Errorf("delegated body:\n%s", got)
	}
}

func TestComposeBody_DelegationHeadingFallsBackWhenAgentEmpty(t *testing.T) {
	f := investigation.Findings{Problem: "p", Delegation: &investigation.DelegationNote{Reasons: []string{"r"}}}
	if got := ComposeBody(f, "", ""); !strings.Contains(got, "## Delegation\n\nNot delegated.") {
		t.Errorf("body:\n%s", got)
	}
}
