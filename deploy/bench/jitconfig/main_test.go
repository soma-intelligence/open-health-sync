// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAppJWT(t *testing.T) {
	key := testKey(t)
	now := time.Date(2025, 12, 19, 0, 0, 0, 0, time.UTC)
	tok, err := appJWT(12345, key, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("parts = %d", len(parts))
	}
	if got := string(b64(t, parts[0])); got != `{"alg":"RS256","typ":"JWT"}` {
		t.Fatalf("header = %s", got)
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iat != now.Unix()-60 || claims.Exp != now.Unix()+540 || claims.Iss != "12345" {
		t.Fatalf("claims = %+v", claims)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], b64(t, parts[2])); err != nil {
		t.Fatalf("signature: %v", err)
	}
}

func testCfg(t *testing.T, api string) config {
	return config{
		API: api, Org: "acme", AppID: 12345, GroupID: 7, Key: testKey(t),
		Labels:     []string{"self-hosted", "linux", "x64", "bench"},
		NamePrefix: "linux-x64-07", Work: "_work",
	}
}

func TestMintJIT(t *testing.T) {
	var calls []string
	var jwt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Errorf("headers on %s", r.URL.Path)
		}
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/orgs/acme/installation":
			jwt = strings.TrimPrefix(auth, "Bearer ")
			if jwt == auth || strings.Count(jwt, ".") != 2 {
				t.Errorf("installation auth not a JWT")
			}
			_, _ = io.WriteString(w, `{"id": 99}`)
		case "/app/installations/99/access_tokens":
			if auth != "Bearer "+jwt {
				t.Errorf("token auth mismatch")
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"ghs_test_secret"}`)
		case "/orgs/acme/actions/runners/generate-jitconfig":
			if auth != "Bearer ghs_test_secret" {
				t.Errorf("generate auth mismatch")
			}
			var body struct {
				Name   string   `json:"name"`
				Group  int64    `json:"runner_group_id"`
				Labels []string `json:"labels"`
				Work   string   `json:"work_folder"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Name != "linux-x64-07-1766102400" || body.Group != 7 || body.Work != "_work" ||
				strings.Join(body.Labels, ",") != "self-hosted,linux,x64,bench" {
				t.Errorf("body = %+v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"runner":{},"encoded_jit_config":"ENCODED"}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	now := time.Date(2025, 12, 19, 0, 0, 0, 0, time.UTC)
	got, err := mintJIT(context.Background(), srv.Client(), testCfg(t, srv.URL), now)
	if err != nil {
		t.Fatal(err)
	}
	if got != "ENCODED" {
		t.Fatalf("got %q", got)
	}
	want := "GET /orgs/acme/installation|POST /app/installations/99/access_tokens|POST /orgs/acme/actions/runners/generate-jitconfig"
	if strings.Join(calls, "|") != want {
		t.Fatalf("calls = %v", calls)
	}
}

func TestJITConfigErrorHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/acme/installation":
			_, _ = io.WriteString(w, `{"id": 99}`)
		case "/app/installations/99/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"ghs_test_secret"}`)
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
		}
	}))
	defer srv.Close()
	_, err := mintJIT(context.Background(), srv.Client(), testCfg(t, srv.URL), time.Now())
	if err == nil {
		t.Fatal("want error")
	}
	for _, s := range []string{"403", "generate-jitconfig"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q lacks %q", err, s)
		}
	}
	if strings.Contains(err.Error(), "ghs_test_secret") {
		t.Errorf("error leaks token: %v", err)
	}
}

func TestLoadConfigMissing(t *testing.T) {
	key := testKey(t)
	pk1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	env := map[string]string{
		"BENCH_GH_ORG": "acme", "BENCH_GH_APP_ID": "12345", "BENCH_GH_APP_KEY": "/k.pem",
		"BENCH_RUNNER_GROUP_ID": "7", "BENCH_RUNNER_LABELS": "self-hosted, linux,x64,bench",
		"BENCH_RUNNER_NAME_PREFIX": "linux-x64-07", "BENCH_RUNNER_WORK": "_work",
	}
	read := func(string) ([]byte, error) { return pk1, nil }
	cfg, err := loadConfig(func(k string) string { return env[k] }, read)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API != "https://api.github.com" || cfg.AppID != 12345 || cfg.GroupID != 7 ||
		strings.Join(cfg.Labels, ",") != "self-hosted,linux,x64,bench" {
		t.Fatalf("cfg = %+v", cfg)
	}
	pk8, _ := x509.MarshalPKCS8PrivateKey(key)
	read8 := func(string) ([]byte, error) {
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8}), nil
	}
	if _, err := loadConfig(func(k string) string { return env[k] }, read8); err != nil {
		t.Fatalf("pkcs8: %v", err)
	}

	for name := range env {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(func(k string) string {
				if k == name {
					return ""
				}
				return env[k]
			}, read)
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want mention of %s", err, name)
			}
		})
	}

	bad := func(string) ([]byte, error) {
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("SECRETCONTENT")}), nil
	}
	_, err = loadConfig(func(k string) string { return env[k] }, bad)
	if err == nil || !strings.Contains(err.Error(), "/k.pem") || strings.Contains(err.Error(), "SECRETCONTENT") {
		t.Fatalf("err = %v", err)
	}
}
