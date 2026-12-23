package identity

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

// SignEnvelope embeds the identity certificate and an Ed25519 signature over
// the envelope with cert and sig cleared.
func SignEnvelope(id *Identity, env *envelope.Envelope) error {
	if id == nil || env == nil {
		return errors.New("sign envelope: nil identity or envelope")
	}
	if id.Cert == nil || len(id.Key) != ed25519.PrivateKeySize {
		return errors.New("sign envelope: incomplete identity")
	}
	out := *env
	out.Cert = ""
	out.Sig = ""
	data, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("sign envelope: %w", err)
	}
	out.Cert = base64.StdEncoding.EncodeToString(id.Cert.Raw)
	out.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(id.Key, data))
	*env = out
	return nil
}

// VerifyEnvelope checks the embedded certificate matches env.From and the
// signature over the envelope body is valid.
func VerifyEnvelope(env *envelope.Envelope) error {
	if env == nil {
		return errors.New("verify envelope: nil envelope")
	}
	if env.Cert == "" || env.Sig == "" {
		return errors.New("verify envelope: unsigned")
	}
	certDER, err := base64.StdEncoding.DecodeString(env.Cert)
	if err != nil {
		return fmt.Errorf("verify envelope: decode cert: %w", err)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return fmt.Errorf("verify envelope: parse cert: %w", err)
	}
	if IDFromCert(cert) != env.From {
		return errors.New("verify envelope: cert does not match from")
	}
	sig, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil {
		return fmt.Errorf("verify envelope: decode sig: %w", err)
	}
	out := *env
	out.Cert = ""
	out.Sig = ""
	data, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("verify envelope: %w", err)
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return errors.New("verify envelope: cert key is not Ed25519")
	}
	if !ed25519.Verify(pub, data, sig) {
		return errors.New("verify envelope: invalid signature")
	}
	return nil
}
