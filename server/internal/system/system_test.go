// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.11.0", "0.10.0", true}, {"v1.0.0", "0.99.9", true}, {"0.10.0", "0.10.0", false}, {"0.9.9", "0.10.0", false},
		{"0.10.1-rc1", "0.10.0", true}, {"garbage", "0.1.0", false}, {"1.2", "1.0.0", false}, {"1.-1.0", "0.0.0", false}} {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestWorse(t *testing.T) {
	var prev, cur map[string]any
	_ = json.Unmarshal([]byte(`{"passed":true,"reallocated_sectors":1,"percentage_used":69,"temperature_c":30}`), &prev)
	_ = json.Unmarshal([]byte(`{"passed":false,"reallocated_sectors":2,"percentage_used":71,"temperature_c":50}`), &cur)
	if got := strings.Join(worse(prev, cur), "; "); got != "health check failed; reallocated_sectors 1 → 2; wear 71 % used" {
		t.Fatalf("worse: %s", got)
	}
	if len(worse(cur, cur)) != 0 {
		t.Fatal("an unchanged sample is worse")
	}
}

func TestRedact(t *testing.T) {
	var doc any
	_ = json.Unmarshal([]byte(`{"a":{"Password":"p1","list":[{"api_token":"t1","ok":"v"}]},"secret_key":"k1","name":"n"}`), &doc)
	out, _ := json.Marshal(redact(doc))
	for _, s := range []string{"p1", "t1", "k1"} {
		if strings.Contains(string(out), s) {
			t.Fatalf("not redacted: %s", out)
		}
	}
	if !strings.Contains(string(out), `"ok":"v"`) || !strings.Contains(string(out), `"name":"n"`) {
		t.Fatalf("too much redacted: %s", out)
	}
}

// TestRedactNotificationAddresses is a webhook or ntfy address carries its secret in the path, the
// query or the topic, also when it is quoted inside an error.
func TestRedactNotificationAddresses(t *testing.T) {
	var doc any
	_ = json.Unmarshal([]byte(`[
		{"type":"webhook","config":{"url":"https://hooks.example.com/services/T0/B0/s3cr3tpath?sig=q1"},
		 "last_error":"Post \"https://hooks.example.com/services/T0/B0/s3cr3tpath\": dial tcp: refused"},
		{"type":"ntfy","config":{"server_url":"https://ntfy.example.org","topic":"t0pic-secret"}},
		{"type":"webdav","config":{"url":"https://alice:pw9@dav.example.net"}},
		{"type":"telegram","config":{"chat_id":"-100123456"}},
		{"note":"see https://example.com/ and http://10.0.0.5 for help"},
		{"webdav":"https://bob:pa ss\"w0rd@dav.example.net/remote.php"},
		{"ntfy":"ntfy.sh/barehost-topic and 192.168.1.10:8080/x"}]`), &doc)
	out, _ := json.Marshal(redact(doc))
	for _, s := range []string{"s3cr3tpath", "sig=q1", "t0pic-secret", "pw9", "alice", "100123456", "bob", "w0rd",
		"barehost-topic"} {
		if strings.Contains(string(out), s) {
			t.Fatalf("%q not redacted: %s", s, out)
		}
	}
	for _, s := range []string{"https://hooks.example.com/", "https://ntfy.example.org", "dial tcp: refused",
		"https://example.com/ and http://10.0.0.5 for help"} {
		if !strings.Contains(string(out), s) {
			t.Fatalf("%q missing: %s", s, out)
		}
	}
}
