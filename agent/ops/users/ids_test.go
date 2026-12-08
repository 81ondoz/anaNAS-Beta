// SPDX-License-Identifier: AGPL-3.0-only

package users

import (
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// the number comes from the backend; the agent refuses one outside the range or already used on the
// host, by any user or group, managed or not.
func TestExplicitIDs(t *testing.T) {
	h, fake := harness(t)
	fake.On("", "groupadd", "-f", "-r", "ananas-users")
	fake.On("", "useradd", "-M", "-N", "-u", "2005", "-g", "ananas-users", "-s", "/usr/sbin/nologin", "-c", "anaNAS", "bob")
	if out := string(h.Call("users.user.create", `{"name":"bob","uid":2005}`, nil)); out != `{"name":"bob","uid":2005}` {
		t.Errorf("result %s", out)
	}
	fake.On("", "groupadd", "-g", "2007", "friends")
	h.Call("users.group.create", `{"name":"friends","gid":2007}`, nil)

	for _, c := range []struct{ params, code string }{
		{`{"name":"carol","uid":2000}`, apierr.AlreadyExists}, // alice
		{`{"name":"carol","uid":1999}`, apierr.InvalidParams},
		{`{"name":"carol","uid":60000}`, apierr.InvalidParams},
		{`{"name":"carol","uid":0}`, apierr.InvalidParams},
		{`{"name":"carol","uid":-1}`, apierr.InvalidParams},
		{`{"name":"carol","uid":"2001"}`, apierr.InvalidParams},
		{`{"name":"carol","uid":2001.5}`, apierr.InvalidParams},
		{`{"name":"carol"}`, apierr.InvalidParams},
	} {
		h.Fail("users.user.create", c.params, c.code)
	}
	for _, c := range []struct{ params, code string }{
		{`{"name":"club","gid":2001}`, apierr.AlreadyExists}, // family
		{`{"name":"club","gid":100}`, apierr.InvalidParams},
		{`{"name":"club","gid":65534}`, apierr.InvalidParams},
		{`{"name":"club"}`, apierr.InvalidParams},
	} {
		h.Fail("users.group.create", c.params, c.code)
	}
}
