// SPDX-License-Identifier: AGPL-3.0-only

// Command step-streak counts days that reach a daily step goal.
//
//	go run ./recipes/step-streak -days 30 -goal 8000
//
// Needs Go 1.23 or later and nothing else. Recipe page: docs/recipes/step-streak.md
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Connection: OHS_URL, OHS_KEY and OHS_USER from the environment, or from the
// file `ohs admin personal setup` writes (~/.ohs.env, or the path in OHS_ENV_FILE).
var baseURL, key, user = settings()

func settings() (string, string, string) {
	path := os.Getenv("OHS_ENV_FILE")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".ohs.env")
	}
	if b, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			name = strings.TrimSpace(name)
			if ok && !strings.HasPrefix(name, "#") && os.Getenv(name) == "" {
				_ = os.Setenv(name, strings.TrimSpace(value))
			}
		}
	}
	var missing []string
	for _, n := range []string{"OHS_URL", "OHS_KEY", "OHS_USER"} {
		if os.Getenv(n) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		fail("missing %s: run `ohs admin personal setup > ~/.ohs.env` first", strings.Join(missing, ", "))
	}
	return strings.TrimRight(os.Getenv("OHS_URL"), "/"), os.Getenv("OHS_KEY"), os.Getenv("OHS_USER")
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

var client = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 2 * time.Minute}}

// dailySteps reads the merged daily summaries, page by page.
func dailySteps(start, end time.Time) map[string]int {
	path := "/v1/users/" + user + "/daily"
	q := url.Values{
		"start": {start.Format(time.DateOnly)},
		"end":   {end.Format(time.DateOnly)},
		"view":  {"merged"},
		"limit": {"1000"},
	}
	steps := map[string]int{}
	for {
		req, err := http.NewRequest("GET", baseURL+path+"?"+q.Encode(), nil)
		if err != nil {
			fail("GET %s: %v", path, err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			fail("cannot reach %s: %v", baseURL, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			fail("GET %s: %d", path, resp.StatusCode)
		}
		var page struct {
			Data []struct {
				Date  string `json:"date"`
				Steps *int   `json:"step_count"`
			} `json:"data"`
			NextCursor string `json:"next_cursor"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			fail("GET %s: invalid daily summaries", path)
		}
		for _, day := range page.Data {
			if day.Steps != nil {
				steps[day.Date] = *day.Steps
			}
		}
		if page.NextCursor == "" {
			return steps
		}
		q.Set("cursor", page.NextCursor)
	}
}

func main() {
	days := flag.Int("days", 30, "number of completed calendar days")
	goal := flag.Int("goal", 8000, "steps needed to reach the daily goal")
	flag.Parse()
	if *days < 1 || *goal < 1 {
		fail("-days and -goal must be positive")
	}

	y, m, d := time.Now().Date()
	end := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -*days)
	steps := dailySteps(start, end)
	if len(steps) == 0 {
		fail("no daily step counts in the last %d days", *days)
	}

	reached, missing, streak, longest := 0, 0, 0, 0
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		count, ok := steps[day.Format(time.DateOnly)]
		if !ok {
			missing++
		}
		if !ok || count < *goal {
			streak = 0
			continue
		}
		reached++
		streak++
		longest = max(longest, streak)
	}

	fmt.Printf("Daily goal: %d steps\n", *goal)
	fmt.Printf("Days at goal: %d of %d\n", reached, *days)
	fmt.Printf("Days without a step count: %d\n", missing)
	fmt.Printf("Longest streak (days): %d\n", longest)
}
