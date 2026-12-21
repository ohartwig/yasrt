// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

// Package openbao reads one short-lived token from OpenBao (or Vault) with
// the ID token of the CI job. It is a login and a read, so it uses net/http
// rather than the client library.
package openbao

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Config says where the token comes from. The zero value means "not
// configured".
type Config struct {
	Addr string
	// AuthMount is the JWT auth mount the job logs in at; empty means "jwt".
	AuthMount string
	Role      string
	IDToken   string
	// Path is read after the login; its data must hold a field `token`.
	Path string

	Backoff time.Duration // first wait between tries; 0 means one second
}

// Enabled reports whether a token is meant to come from OpenBao at all.
func (c Config) Enabled() bool { return c.Path != "" }

// ErrRefused marks an answer that will not change on a retry: the role does
// not exist, does not accept this project, or may not read the path.
var ErrRefused = errors.New("refused by OpenBao")

const tries = 3

// Token logs in and reads the token at c.Path.
func Token(ctx context.Context, c Config) (string, error) {
	if c.Addr == "" || c.Role == "" || c.IDToken == "" {
		return "", fmt.Errorf("incomplete OpenBao configuration: address=%t role=%t id token=%t",
			c.Addr != "", c.Role != "", c.IDToken != "")
	}
	mount := c.AuthMount
	if mount == "" {
		mount = "jwt"
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	body := map[string]string{"role": c.Role, "jwt": c.IDToken}
	if err := c.call(ctx, http.MethodPost, "auth/"+mount+"/login", body, "", &login); err != nil {
		return "", err
	}
	if login.Auth.ClientToken == "" {
		return "", errors.New("OpenBao login answered without a client token")
	}
	var secret struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, c.Path, nil, login.Auth.ClientToken, &secret); err != nil {
		return "", err
	}
	if secret.Data.Token == "" {
		return "", fmt.Errorf("OpenBao %s holds no field `token`", c.Path)
	}
	return secret.Data.Token, nil
}

func (c Config) call(ctx context.Context, method, path string, body any, token string, out any) error {
	wait := c.Backoff
	if wait <= 0 {
		wait = time.Second
	}
	for attempt := 1; ; attempt++ {
		err := c.once(ctx, method, path, body, token, out)
		if err == nil || errors.Is(err, ErrRefused) || attempt == tries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// once sends one request. Errors name the method, path and status only: the
// response of a login or a read is never quoted, it may carry a token.
func (c Config) once(ctx context.Context, method, path string, body any, token string, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Addr, "/")+"/v1/"+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return fmt.Errorf("OpenBao %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return fmt.Errorf("OpenBao %s %s: HTTP %d", method, path, resp.StatusCode)
	case resp.StatusCode >= 400:
		return fmt.Errorf("%w: %s %s: HTTP %d", ErrRefused, method, path, resp.StatusCode)
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), out); err != nil {
		return fmt.Errorf("OpenBao %s %s: the answer is not the expected JSON", method, path)
	}
	return nil
}
