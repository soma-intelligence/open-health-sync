// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

// mountTwin serves the digital twin (docs/twin.md). The routes are mounted
// with the twin off too, so the scopes still answer; then they are 404.
func (s *server) mountTwin(mux *http.ServeMux) {
	s.userRoute(mux, auth.UserRead, "GET /v1/users/{id}/twin/daily", twinRoute(s, read.TwinDailyForecast))
	s.userRoute(mux, auth.UserRead, "GET /v1/users/{id}/twin/glucose", twinRoute(s, read.TwinGlucoseForecast))
	s.userRoute(mux, auth.UserRead, "GET /v1/users/{id}/twin/accuracy", twinRoute(s, read.TwinAccuracyOf))
}

// plannedMeal reads meal_carbs and meal_in, which only the glucose forecast uses.
func plannedMeal(v url.Values, q *read.TwinQuery) error {
	carbs, in := v.Get("meal_carbs"), v.Get("meal_in")
	if carbs == "" {
		if in != "" {
			return errors.New("meal_in: needs meal_carbs")
		}
		return nil
	}
	grams, err := strconv.ParseFloat(carbs, 64)
	if err != nil {
		return errors.New("meal_carbs: not a number")
	}
	minutes := 0
	if in != "" {
		if minutes, err = strconv.Atoi(in); err != nil {
			return errors.New("meal_in: not a whole number of minutes")
		}
	}
	q.Meal, err = read.PlanTwinMeal(grams, minutes)
	return err
}

func twinRoute[T any](s *server, fn func(context.Context, read.Querier, uuid.UUID, uuid.UUID, read.TwinQuery) (T, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.d.Twin {
			problem(w, http.StatusNotFound, "the digital twin is off on this instance (OHS_TWIN)")
			return
		}
		p, user, ok := pathUser(w, r)
		if !ok {
			return
		}
		q := read.TwinQuery{Now: time.Now()}
		if v := r.URL.Query().Get("tz"); v != "" {
			loc, err := time.LoadLocation(v)
			if err != nil || v == "Local" {
				badRequest(w, "tz: not an IANA time zone name such as Europe/Paris")
				return
			}
			q.Location = loc
		}
		if err := plannedMeal(r.URL.Query(), &q); err != nil {
			badRequest(w, err.Error())
			return
		}
		var ranked read.Query
		s.mergePolicy(r, p.TenantID, user, &ranked)
		q.Policy = ranked.Policy
		out, err := fn(r.Context(), s.d.Pool, p.TenantID, user, q)
		if err != nil {
			readError(w, r, err, "user")
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}
