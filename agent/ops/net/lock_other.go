// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package net

import "context"

// flock is a no-op off Linux, where the agent never runs.
func flock(context.Context, string) (func(), error) { return func() {}, nil }
