// SPDX-License-Identifier: AGPL-3.0-only

// Command bench-jitconfig mints a single-use just-in-time runner config for the
// benchmark VM through a GitHub App. It runs as root before each runner start,
// so the unprivileged runner user never sees the App key. Stdout carries only
// the encoded JIT config; errors go to stderr and never include a token.
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type config struct {
	API, Org   string
	AppID      int64
	GroupID    int64
	Key        *rsa.PrivateKey
	Labels     []string
	NamePrefix string
	Work       string
}

func loadConfig(getenv func(string) string, readFile func(string) ([]byte, error)) (config, error) {
	cfg := config{API: getenv("BENCH_GH_API")}
	if cfg.API == "" {
		cfg.API = "https://api.github.com"
	}
	req := func(name string) (string, error) {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return "", fmt.Errorf("%s is not set", name)
		}
		return v, nil
	}
	reqInt := func(name string) (int64, error) {
		v, err := req(name)
		if err != nil {
			return 0, err
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s is not an integer", name)
		}
		return n, nil
	}
	var err error
	if cfg.Org, err = req("BENCH_GH_ORG"); err != nil {
		return cfg, err
	}
	if cfg.AppID, err = reqInt("BENCH_GH_APP_ID"); err != nil {
		return cfg, err
	}
	keyPath, err := req("BENCH_GH_APP_KEY")
	if err != nil {
		return cfg, err
	}
	if cfg.GroupID, err = reqInt("BENCH_RUNNER_GROUP_ID"); err != nil {
		return cfg, err
	}
	labels, err := req("BENCH_RUNNER_LABELS")
	if err != nil {
		return cfg, err
	}
	for _, l := range strings.Split(labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			cfg.Labels = append(cfg.Labels, l)
		}
	}
	if cfg.NamePrefix, err = req("BENCH_RUNNER_NAME_PREFIX"); err != nil {
		return cfg, err
	}
	if cfg.Work, err = req("BENCH_RUNNER_WORK"); err != nil {
		return cfg, err
	}
	raw, err := readFile(keyPath)
	if err != nil {
		return cfg, fmt.Errorf("read BENCH_GH_APP_KEY: %w", err)
	}
	if cfg.Key, err = parseKey(raw); err != nil {
		return cfg, fmt.Errorf("BENCH_GH_APP_KEY %s: %w", keyPath, err)
	}
	return cfg, nil
}

func parseKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("not a PEM file")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
	}
	return nil, errors.New("not an RSA private key (PKCS#1 or PKCS#8)")
}

func appJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{
		"iat": now.Unix() - 60,
		"exp": now.Unix() + 540,
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}
	signing := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("sign app JWT failed")
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// call performs one API request and decodes a successful answer into out.
// Errors carry the endpoint label, the status and the API message only.
func call(ctx context.Context, hc *http.Client, method, endpoint, bearer string, body any, wantStatus int, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return errors.New("build request failed")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s %s: %w", method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != wantStatus {
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &m)
		return fmt.Errorf("%s %s: status %d: %s", method, req.URL.Path, resp.StatusCode, m.Message)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: unreadable answer", method, req.URL.Path)
	}
	return nil
}

func mintJIT(ctx context.Context, hc *http.Client, cfg config, now time.Time) (string, error) {
	jwt, err := appJWT(cfg.AppID, cfg.Key, now)
	if err != nil {
		return "", err
	}
	api := strings.TrimRight(cfg.API, "/")
	org := url.PathEscape(cfg.Org)

	var inst struct {
		ID int64 `json:"id"`
	}
	if err := call(ctx, hc, http.MethodGet, api+"/orgs/"+org+"/installation", jwt, nil, http.StatusOK, &inst); err != nil {
		return "", err
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := call(ctx, hc, http.MethodPost, api+"/app/installations/"+strconv.FormatInt(inst.ID, 10)+"/access_tokens", jwt, nil, http.StatusCreated, &tok); err != nil {
		return "", err
	}
	if tok.Token == "" {
		return "", errors.New("access_tokens: empty token")
	}
	var out struct {
		Encoded string `json:"encoded_jit_config"`
	}
	body := map[string]any{
		"name":            fmt.Sprintf("%s-%d", cfg.NamePrefix, now.Unix()),
		"runner_group_id": cfg.GroupID,
		"labels":          cfg.Labels,
		"work_folder":     cfg.Work,
	}
	if err := call(ctx, hc, http.MethodPost, api+"/orgs/"+org+"/actions/runners/generate-jitconfig", tok.Token, body, http.StatusCreated, &out); err != nil {
		return "", err
	}
	if out.Encoded == "" {
		return "", errors.New("generate-jitconfig: empty encoded_jit_config")
	}
	return out.Encoded, nil
}

func main() {
	cfg, err := loadConfig(os.Getenv, os.ReadFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench-jitconfig:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	enc, err := mintJIT(ctx, &http.Client{Timeout: 30 * time.Second}, cfg, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench-jitconfig:", err)
		cancel()
		os.Exit(1)
	}
	fmt.Println(enc)
}
