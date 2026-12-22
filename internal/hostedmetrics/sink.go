// SPDX-License-Identifier: AGPL-3.0-only

// Package hostedmetrics records opt-in hosted samples outcomes locally.
package hostedmetrics

import (
	"time"

	"github.com/google/uuid"
)

type observation struct {
	tenant        uuid.UUID
	at            time.Time
	class, result string
}

// ObserveRead accepts external reads and anonymous error classes only.
// The handoff contains no project reference for an unsuccessful request.
func (q *Queue) ObserveRead(tenantID uuid.UUID, at time.Time, status int, complete, externalProjectKey, nonempty bool) {
	if q == nil {
		return
	}
	if status < 200 || status >= 600 {
		q.Gap()
		return
	}
	o := observation{at: at.UTC(), class: [...]string{"2xx", "3xx", "4xx", "5xx"}[status/100-2]}
	if status == 200 && complete && externalProjectKey {
		if tenantID == uuid.Nil {
			q.Gap()
			return
		}
		o.tenant = tenantID
		o.result = "empty"
		if nonempty {
			o.result = "nonempty"
		}
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.closed {
		return
	}
	select {
	case q.pending <- o:
	default:
		q.Gap()
	}
}

// Gap invalidates the run, including when trusted actor classification is missing.
func (q *Queue) Gap() {
	if q == nil {
		return
	}
	select {
	case q.loss <- struct{}{}:
	default:
	}
}
