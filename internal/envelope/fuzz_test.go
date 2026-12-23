package envelope

import (
	"encoding/json"
	"testing"
)

func FuzzEnvelopeValidate(f *testing.F) {
	valid := `{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"request","from":"a","to":"b","method":"sys.ping","ts":"2026-01-01T00:00:00Z"}`
	resp := `{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"response","from":"b","to":"a","reply_to":"fedcba9876543210fedcba9876543210","ts":"2026-01-01T00:00:00Z","body":{}}`
	event := `{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"event","from":"a","to":"b","method":"agent.msg","ts":"2026-01-01T00:00:00Z","body":{"text":"hi"}}`
	for _, seed := range []string{
		valid, resp, event,
		`{}`,
		`{"v":2,"id":"bad","type":"nope","method":"Bad.Method"}`,
		`{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"response","from":"a","to":"b","ts":"2026-01-01T00:00:00Z"}`,
		`{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"event","from":"a","to":"b","method":"agent.msg","ts":"2026-01-01T00:00:00Z","cert":"x"}`,
		`not json`,
		`null`,
		`[]`,
		`{"v":1,"id":"0123456789abcdef0123456789abcdef","type":"request","from":"a","to":"b","method":"sys.ping","ts":"bad-time","timeout_ms":-1}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var e Envelope
		if err := json.Unmarshal(data, &e); err != nil {
			return
		}
		_ = e.Validate()
	})
}
