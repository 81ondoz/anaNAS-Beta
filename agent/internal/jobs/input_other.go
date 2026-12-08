// SPDX-License-Identifier: AGPL-3.0-only

//go:build !unix

package jobs

import (
	"context"
	"errors"
	"time"
)

func mkfifo(string) error { return errors.New("job input needs a Unix host") }

func deliver(context.Context, string, []byte, time.Duration) error {
	return errors.New("job input needs a Unix host")
}
