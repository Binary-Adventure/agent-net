package identity

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

func TestSignVerifyEnvelope(t *testing.T) {
	id, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	env := envelope.Envelope{
		V:      1,
		ID:     envelope.NewID(),
		Type:   envelope.TypeEvent,
		From:   id.ID,
		To:     other.ID,
		Method: "agent.msg",
		TS:     time.Now().UTC(),
		Body:   json.RawMessage(`{"text":"hi"}`),
	}
	if err := SignEnvelope(id, &env); err != nil {
		t.Fatalf("SignEnvelope: %v", err)
	}
	if env.Cert == "" || env.Sig == "" {
		t.Fatalf("signed envelope missing cert/sig: %+v", env)
	}

	data, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var round envelope.Envelope
	if err := json.Unmarshal(data, &round); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEnvelope(&round); err != nil {
		t.Fatalf("VerifyEnvelope after roundtrip: %v", err)
	}

	tampered := round
	tampered.Body = json.RawMessage(`{"text":"bye"}`)
	if err := VerifyEnvelope(&tampered); err == nil {
		t.Fatalf("tampered body verified")
	}

	tampered = round
	tampered.From = other.ID
	if err := VerifyEnvelope(&tampered); err == nil {
		t.Fatalf("tampered from verified")
	}

	sig, err := base64.StdEncoding.DecodeString(round.Sig)
	if err != nil {
		t.Fatal(err)
	}
	sig[0] ^= 0xff
	tampered = round
	tampered.Sig = base64.StdEncoding.EncodeToString(sig)
	if err := VerifyEnvelope(&tampered); err == nil {
		t.Fatalf("tampered sig verified")
	}

	unsigned := round
	unsigned.Cert = ""
	unsigned.Sig = ""
	if err := VerifyEnvelope(&unsigned); err == nil {
		t.Fatalf("unsigned envelope verified")
	}

	if err := VerifyEnvelope(nil); err == nil {
		t.Fatalf("nil envelope verified")
	}

	// Signed by another identity but claiming id.ID fails cert/from match.
	bad := envelope.Envelope{
		V: 1, ID: envelope.NewID(), Type: envelope.TypeEvent, From: id.ID, To: other.ID,
		Method: "agent.msg", TS: time.Now().UTC(),
	}
	if err := SignEnvelope(other, &bad); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEnvelope(&bad); err == nil {
		t.Fatalf("envelope signed by wrong identity verified")
	}

	badSigLen := round
	badSigLen.Sig = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize-1))
	if err := VerifyEnvelope(&badSigLen); err == nil {
		t.Fatalf("short signature verified")
	}
}
