// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"fmt"
	"strings"
	"testing"
)

// Every mirrored message takes the account and the incident, used or not, without a formatting error (the
// account_disabled message read "...%!(EXTRA string=g1)").
func TestMirroredMessagesFormat(t *testing.T) {
	for typ, m := range mirrored {
		got := fmt.Sprintf(m.message, "f10mal", "g1")
		if strings.Contains(got, "%!") {
			t.Errorf("%s: %q", typ, got)
		}
	}
}
