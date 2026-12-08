// SPDX-License-Identifier: AGPL-3.0-only

package notifications

import (
	"testing"

	"github.com/81ondoz/ananas/server/internal/eventlog"
)

func TestRuleMatches(t *testing.T) {
	ev := eventlog.Event{Type: "cloudsync.session.expired", Severity: eventlog.Warning}
	for _, c := range []struct {
		r    rule
		want bool
	}{
		{rule{Pattern: "cloudsync.session.expired", MinSeverity: "warning", Enabled: true}, true},
		{rule{Pattern: "cloudsync.session.", MinSeverity: "info", Enabled: true}, true},
		{rule{Pattern: "cloudsync.session", MinSeverity: "info", Enabled: true}, false}, // a prefix ends with a dot
		{rule{Pattern: "cloudsync.sess", MinSeverity: "info", Enabled: true}, false},
		{rule{Pattern: "*", MinSeverity: "error", Enabled: true}, false},
		{rule{Pattern: "*", MinSeverity: "warning", Enabled: false}, false},
	} {
		if got := c.r.matches(ev); got != c.want {
			t.Errorf("%+v: %v", c.r, got)
		}
	}
}

func TestValidateKeepsOnlyTheFieldsOfTheType(t *testing.T) {
	c := Config{URL: "https://hooks.example.com/x", Host: "smtp.example.com", To: []string{"a@b.c"}}
	if err := validate(Webhook, &c, false); err != nil || c.Host != "" || len(c.To) != 0 {
		t.Fatalf("%v %+v", err, c)
	}
	for _, bad := range []Config{{Server: "https://ntfy.sh", Topic: "a/b"}, {Server: "javascript:alert(1)", Topic: "a"}} {
		if validate(Ntfy, &bad, false) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if oneLine("a\r\nBcc: x") != "a  Bcc: x" {
		t.Fatal("header injection")
	}
}
