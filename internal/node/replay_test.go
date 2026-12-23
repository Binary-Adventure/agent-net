package node

import (
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
)

func TestPeerAllowed(t *testing.T) {
	cases := []struct {
		name  string
		allow []string
		deny  []string
		id    string
		pname string
		want  bool
	}{
		{name: "no lists allows", id: "alpha-id", pname: "alpha", want: true},
		{name: "deny by name case-insensitive", deny: []string{"ALPHA"}, id: "alpha-id", pname: "alpha", want: false},
		{name: "deny by id", deny: []string{"alpha-id"}, id: "alpha-id", pname: "alpha", want: false},
		{name: "deny other does not match", deny: []string{"beta"}, id: "alpha-id", pname: "alpha", want: true},
		{name: "allow by name case-insensitive", allow: []string{"Alpha"}, id: "alpha-id", pname: "alpha", want: true},
		{name: "allow by id", allow: []string{"alpha-id"}, id: "alpha-id", pname: "alpha", want: true},
		{name: "allow list rejects others", allow: []string{"beta"}, id: "alpha-id", pname: "alpha", want: false},
		{name: "deny wins over allow", allow: []string{"alpha"}, deny: []string{"ALPHA"}, id: "alpha-id", pname: "alpha", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &Node{cfg: &config.Config{AllowPeers: tc.allow, DenyPeers: tc.deny}}
			if got := n.peerAllowed(tc.id, tc.pname); got != tc.want {
				t.Fatalf("peerAllowed(%q, %q) = %v, want %v", tc.id, tc.pname, got, tc.want)
			}
		})
	}
}

func TestSeenReplay(t *testing.T) {
	n := &Node{seen: map[string]time.Time{}}
	if n.seenBefore("0123456789abcdef0123456789abcdef") {
		t.Fatalf("fresh node reported id as seen")
	}
	n.markSeen("0123456789abcdef0123456789abcdef")
	if !n.seenBefore("0123456789abcdef0123456789abcdef") {
		t.Fatalf("marked id not reported as seen")
	}
	if n.seenBefore("fedcba9876543210fedcba9876543210") {
		t.Fatalf("different id reported as seen")
	}
	n.seen["old"] = time.Now().Add(-25 * time.Hour)
	if n.seenBefore("old") {
		t.Fatalf("stale id reported as seen")
	}
	if _, ok := n.seen["old"]; ok {
		t.Fatalf("stale entry not pruned")
	}
	// Zero-value map still works for markSeen.
	empty := &Node{}
	empty.markSeen("x")
	if !empty.seenBefore("x") {
		t.Fatalf("markSeen on zero Node failed")
	}
}
