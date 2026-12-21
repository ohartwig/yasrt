// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohartwig/yasrt/internal/forge"
)

func bao(t *testing.T, loginStatus int) forge.Getenv {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/jwt-ci/login", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(loginStatus)
		io.WriteString(w, `{"auth":{"client_token":"client"}}`)
	})
	mux.HandleFunc("GET /v1/gitlab/token/release/42", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":{"token":"project-token"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return func(k string) string {
		return map[string]string{
			"YASRT_OPENBAO_ADDR": srv.URL, "YASRT_OPENBAO_AUTH_MOUNT": "jwt-ci",
			"YASRT_OPENBAO_ROLE": "ci-release", "YASRT_OPENBAO_ID_TOKEN": "id",
			"YASRT_OPENBAO_PUSH_TOKEN_PATH": "gitlab/token/release/42",
		}[k]
	}
}

func TestPushTokenSaysWhoseTokenItIs(t *testing.T) {
	unset := func(string) string { return "" }
	direct := func(k string) string { return map[string]string{pushTokenEnv: "given"}[k] }
	for _, tc := range []struct {
		name, want, log string
		env             forge.Getenv
	}{
		{"from OpenBao", "project-token", "project token from OpenBao", bao(t, http.StatusOK)},
		{"no role for this project", "", "FALLBACK: pushing the release with the CI token", bao(t, http.StatusBadRequest)},
		{"not configured", "", "no push token is configured", unset},
		{"given directly", "given", "token from YASRT_PUSH_TOKEN", direct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			got, err := pushToken(t.Context(), tc.env, slog.New(slog.NewTextHandler(&buf, nil)))
			if err != nil || got != tc.want {
				t.Fatalf("token = %q err = %v, want %q", got, err, tc.want)
			}
			if !strings.Contains(buf.String(), tc.log) {
				t.Errorf("log does not say %q:\n%s", tc.log, buf.String())
			}
			if tc.want != "" && strings.Contains(buf.String(), tc.want) && tc.want != "given" {
				t.Errorf("the token is in the log:\n%s", buf.String())
			}
		})
	}
}

// An unreachable OpenBao stops the release before anything is written; it
// must not quietly turn into a push under another identity.
func TestPushTokenOutageIsNotAFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the retries")
	}
	if got, err := pushToken(t.Context(), bao(t, http.StatusBadGateway), slog.New(slog.DiscardHandler)); err == nil {
		t.Errorf("token = %q without an error", got)
	}
}

func TestReleaseStopsBeforeWritingWhenOpenBaoIsDown(t *testing.T) {
	f := newFixture(t, "product: image\n")
	f.tr.CommitFile("src/main.go", "1", "feat: first release")
	f.tr.WithRemote()
	if got := f.next("--output", f.envPath); got != exitOK {
		t.Fatalf("next = %d", got)
	}
	env := bao(t, http.StatusBadGateway)
	for _, k := range []string{"ADDR", "AUTH_MOUNT", "ROLE", "ID_TOKEN", "PUSH_TOKEN_PATH"} {
		t.Setenv("YASRT_OPENBAO_"+k, env("YASRT_OPENBAO_"+k))
	}
	if got := f.release("--input", f.envPath); got != exitError {
		t.Errorf("release = %d, want %d", got, exitError)
	}
	if tags := f.tr.RemoteTags(); len(tags) != 0 {
		t.Errorf("remote tags = %q", tags)
	}
}
