package cmd

import (
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/triage"
)

func TestShouldInvestigateFirstTouch(t *testing.T) {
	cases := []struct {
		name   string
		result triage.Result
		want   bool
	}{
		{"bug report investigates", triage.Result{Category: "bug", Confidence: 0.8, Intent: "report"}, true},
		{"bug question converses", triage.Result{Category: "bug", Confidence: 0.8, Intent: "question"}, false},
		{"bug action converses", triage.Result{Category: "bug", Confidence: 0.8, Intent: "action"}, false},
		{"missing intent falls back to report", triage.Result{Category: "bug", Confidence: 0.8}, true},
		{"feature report investigates", triage.Result{Category: "feature", Confidence: 0.6, Intent: "report"}, true},
		{"low confidence never investigates", triage.Result{Category: "bug", Confidence: 0.3, Intent: "report"}, false},
		{"question category never investigates", triage.Result{Category: "question", Confidence: 0.9, Intent: "report"}, false},
	}
	for _, c := range cases {
		if got := shouldInvestigateFirstTouch(&c.result); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHasPriorThreadState(t *testing.T) {
	db, err := state.OpenDBAt(":memory:")
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer db.Close()

	if hasPriorThreadState(db, "t1") {
		t.Error("fresh thread has no prior state")
	}
	if err := db.SaveThreadMemory("t1", "C1", "summary", "response"); err != nil {
		t.Fatalf("SaveThreadMemory: %v", err)
	}
	if !hasPriorThreadState(db, "t1") {
		t.Error("thread memory counts as prior state")
	}

	if err := db.SaveInvestigation(&state.InvestigationRecord{
		ID: "i1", ThreadTS: "t2", Channel: "C1", FindingsJSON: "{}", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveInvestigation: %v", err)
	}
	if !hasPriorThreadState(db, "t2") {
		t.Error("an investigation record counts as prior state")
	}

	if hasPriorThreadState(nil, "t1") {
		t.Error("nil DB has no prior state")
	}

	// An investigation record older than priorThreadStateWindow (7 days)
	// must not count — a stale thread gets a fresh triage-routed look
	// instead of converging forever (Fix 6). SaveInvestigation preserves
	// the given CreatedAt verbatim, so this back-dates the row directly.
	if err := db.SaveInvestigation(&state.InvestigationRecord{
		ID: "i2", ThreadTS: "t3", Channel: "C1", FindingsJSON: "{}",
		CreatedAt: time.Now().Add(-priorThreadStateWindow - time.Hour),
	}); err != nil {
		t.Fatalf("SaveInvestigation (expired): %v", err)
	}
	if hasPriorThreadState(db, "t3") {
		t.Error("an investigation record older than priorThreadStateWindow must not count as prior state")
	}
}

var routingIncidentCfg = config.IncidentConfig{
	Mode:     "live",
	Channels: map[string]config.IncidentChannel{"incidents": {Team: "OPS"}},
}

var routingAllowlist = []string{"B_SENTRY"}

func TestRouting_BotAlertInIncidentChannelGoesToIncident(t *testing.T) {
	msg := &islack.IncomingMessage{Timestamp: "1.1", IsBot: true, BotID: "B_SENTRY", Text: "alert"}
	ch, ok := incidentRoute(msg, "incidents", routingAllowlist, routingIncidentCfg)
	if !ok || ch.Team != "OPS" {
		t.Fatalf("expected incident route to OPS, got %+v, %v", ch, ok)
	}
	if _, ok := incidentRoute(msg, "general", routingAllowlist, routingIncidentCfg); ok {
		t.Error("non-incident channel must not route to incident")
	}
	other := &islack.IncomingMessage{Timestamp: "1.1", IsBot: true, BotID: "B_OTHER"}
	if _, ok := incidentRoute(other, "incidents", routingAllowlist, routingIncidentCfg); ok {
		t.Error("non-allowlisted bot must not route to incident")
	}
}

func TestRouting_HumanInIncidentChannelNotIncident(t *testing.T) {
	msg := &islack.IncomingMessage{Timestamp: "1.1", User: "U1", Text: "is prod down?", IsMention: true}
	if _, ok := incidentRoute(msg, "incidents", routingAllowlist, routingIncidentCfg); ok {
		t.Error("human message must not route to incident")
	}
}

func TestRouting_BotThreadReplyNotIncident(t *testing.T) {
	msg := &islack.IncomingMessage{Timestamp: "1.2", ThreadTimestamp: "1.1", IsBot: true, BotID: "B_SENTRY"}
	if _, ok := incidentRoute(msg, "incidents", routingAllowlist, routingIncidentCfg); ok {
		t.Error("bot thread reply must not route to incident")
	}
}

func TestRouting_ModeOffUsesBotIntake(t *testing.T) {
	off := routingIncidentCfg
	off.Mode = "off"
	msg := &islack.IncomingMessage{Timestamp: "1.1", IsBot: true, BotID: "B_SENTRY"}
	if _, ok := incidentRoute(msg, "incidents", routingAllowlist, off); ok {
		t.Error("mode off must keep today's bot-intake routing")
	}
}

// TestIsSentryActivityNotice: Sentry posts status changes (assigned,
// resolved, ...) into the alert thread with an activity_notification link —
// including the assignment toad itself makes after filing. They report a
// change someone already made, so they must never reach triage or digest.
// Real alerts carry referrer=issue-slack and must still pass.
func TestIsSentryActivityNotice(t *testing.T) {
	cases := []struct {
		name string
		msg  islack.IncomingMessage
		want bool
	}{
		{"toad's own assignment", islack.IncomingMessage{IsBot: true, ThreadTimestamp: "1.0",
			Text: "<mailto:toad-3ee7f4@proxy-user.sentry.io|toad-3ee7f4@proxy-user.sentry.io> assigned <https://scaler-lf.sentry.io/issues/7846842376/?referrer=activity_notification&amp;notification_uuid=x|EXCEL-SERVICE-5F> to <mailto:leander@example.com|leander@example.com>"}, true},
		{"human resolve", islack.IncomingMessage{IsBot: true, ThreadTimestamp: "1.0",
			Text: "<mailto:ika@example.com|ika@example.com> marked <https://scaler-lf.sentry.io/issues/7291622575/?referrer=activity_notification&amp;notification_uuid=y|SCALER-VUE-FRONTEND-1AR> as resolved"}, true},
		{"real alert", islack.IncomingMessage{IsBot: true,
			Text: "🔴 <https://scaler-lf.sentry.io/issues/7876597922/?environment=production&amp;referrer=issue-slack|*FatalError*>"}, false},
		{"human quoting a notice", islack.IncomingMessage{IsBot: false, ThreadTimestamp: "1.0",
			Text: "why was this ?referrer=activity_notification assigned to me"}, false},
	}
	for _, c := range cases {
		if got := isSentryActivityNotice(&c.msg); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
