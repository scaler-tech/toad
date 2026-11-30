package owner

import "github.com/scaler-tech/toad/internal/config"

const rotationCursorKey = "incident_rr_cursor"

// SettingsStore persists small key/value settings (state.DB satisfies it).
// GetSetting returns "" for a missing key.
type SettingsStore interface {
	GetSetting(string) (string, error)
	SetSetting(string, string) error
}

// nextInRotation returns the active roster member after the stored cursor,
// wrapping around, and persists the choice as the new cursor. A cursor that is
// empty or no longer an active member starts at the first active member.
// Returns "" when no member is active.
func nextInRotation(store SettingsStore, roster []config.RosterMember) (string, error) {
	var active []string
	for _, m := range roster {
		if m.IsActive() {
			active = append(active, m.Email)
		}
	}
	if len(active) == 0 {
		return "", nil
	}
	cursor, err := store.GetSetting(rotationCursorKey)
	if err != nil {
		return "", err
	}
	next := active[0]
	for i, e := range active {
		if e == cursor {
			next = active[(i+1)%len(active)]
			break
		}
	}
	if err := store.SetSetting(rotationCursorKey, next); err != nil {
		return "", err
	}
	return next, nil
}
