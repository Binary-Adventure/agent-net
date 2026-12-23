package relay

import (
	"strings"
	"testing"
	"time"
)

func TestInviteExpiryAndOneTime(t *testing.T) {
	base := Invite{V: 1, RelayURL: "https://192.0.2.10:8443", RelayID: nodeA, NetworkToken: "secret-token"}

	future := base
	future.ExpiresAt = time.Now().Add(time.Hour).Unix()
	future.OneTime = true
	future.ID = NewInviteID()
	if !validHexID(future.ID) {
		t.Fatalf("NewInviteID = %q, not 32 hex chars", future.ID)
	}
	if NewInviteID() == future.ID {
		t.Fatalf("NewInviteID returned duplicate")
	}
	code, err := EncodeInvite(future)
	if err != nil {
		t.Fatalf("EncodeInvite future: %v", err)
	}
	got, err := ParseInvite(code)
	if err != nil {
		t.Fatalf("ParseInvite future: %v", err)
	}
	if got != future {
		t.Fatalf("parsed invite = %+v, want %+v", got, future)
	}

	past := base
	past.ExpiresAt = time.Now().Add(-time.Hour).Unix()
	code, err = EncodeInvite(past)
	if err != nil {
		t.Fatalf("EncodeInvite past: %v", err)
	}
	if _, err := ParseInvite(code); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("ParseInvite expired = %v, want invite expired", err)
	}

	neg := base
	neg.ExpiresAt = -1
	if _, err := EncodeInvite(neg); err == nil {
		t.Fatalf("EncodeInvite accepted negative expires_at")
	}

	noID := base
	noID.OneTime = true
	if _, err := EncodeInvite(noID); err == nil {
		t.Fatalf("EncodeInvite accepted one-time invite without id")
	}
	badID := base
	badID.OneTime = true
	badID.ID = "not-hex"
	if _, err := EncodeInvite(badID); err == nil {
		t.Fatalf("EncodeInvite accepted one-time invite with bad id")
	}
	upperID := base
	upperID.OneTime = true
	upperID.ID = strings.ToUpper(NewInviteID())
	if _, err := EncodeInvite(upperID); err == nil {
		t.Fatalf("EncodeInvite accepted uppercase invite id")
	}
}
