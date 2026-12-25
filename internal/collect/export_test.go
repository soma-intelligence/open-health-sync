// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"context"
	"time"
)

// SetInboundReadTimeout shortens the notification body deadline for a test
// and returns the restore function.
func SetInboundReadTimeout(d time.Duration) (restore func()) {
	old := inboundReadTimeout
	inboundReadTimeout = d
	return func() { inboundReadTimeout = old }
}

// SetRevokeTimeout shortens the provider budget of a disconnect or a
// RevokeAll for a test and returns the restore function.
func SetRevokeTimeout(d time.Duration) (restore func()) {
	old := revokeTimeout
	revokeTimeout = d
	return func() { revokeTimeout = old }
}

// SetAppSubsLimits shortens the time one set of keys and one pass get for the
// application subscriptions.
func (s *Scheduler) SetAppSubsLimits(target, pass time.Duration) {
	s.appSubs.target, s.appSubs.pass = target, pass
}

// AppSubsLoop runs the loop of the application subscriptions alone.
func (s *Scheduler) AppSubsLoop(ctx context.Context) { s.appSubsLoop(ctx) }
