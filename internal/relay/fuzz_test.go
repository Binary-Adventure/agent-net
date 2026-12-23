package relay

import (
	"testing"
)

func FuzzParseInvite(f *testing.F) {
	valid, err := EncodeInvite(Invite{
		V:            1,
		RelayURL:     "https://192.0.2.10:8443",
		RelayID:      nodeA,
		NetworkToken: "secret-token",
		Name:         "friends",
	})
	if err != nil {
		f.Fatalf("EncodeInvite: %v", err)
	}
	for _, seed := range []string{
		valid,
		"invite:" + valid,
		"  " + valid + "  ",
		"",
		"agentnet://join/",
		"agentnet://join/!!!",
		"agentnet://join/eyJ2IjoyfQ",
		"http://example.com",
		"agentnet://join/eyJ2IjoxLCJyZWxheV91cmwiOiJodHRwOi8veCIsInJlbGF5X2lkIjoiYSIsIm5ldHdvcmtfdG9rZW4iOiJ0In0",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, code string) {
		_, _ = ParseInvite(code)
	})
}
