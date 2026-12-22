// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package openbao_test

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ohartwig/yasrt/internal/openbao"
)

func server(t *testing.T, loginStatus, readStatus *atomic.Int32, logins *atomic.Int32) openbao.Config {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/ci/login", func(w http.ResponseWriter, r *http.Request) {
		logins.Add(1)
		var body map[string]string
		if err := json.UnmarshalRead(r.Body, &body); err != nil || body["role"] != "release" || body["jwt"] != "id-token" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if s := loginStatus.Load(); s != 0 {
			w.WriteHeader(int(s))
			io.WriteString(w, `{"errors":["secret detail"]}`)
			return
		}
		io.WriteString(w, `{"auth":{"client_token":"client"}}`)
	})
	mux.HandleFunc("GET /v1/gitlab/token/release/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "client" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if s := readStatus.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		io.WriteString(w, `{"data":{"token":"project-token"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return openbao.Config{Addr: srv.URL + "/", AuthMount: "ci", Role: "release", IDToken: "id-token",
		Path: "gitlab/token/release/42", Backoff: time.Millisecond}
}

func TestTokenLogsInAndReads(t *testing.T) {
	var login, read, n atomic.Int32
	got, err := openbao.Token(t.Context(), server(t, &login, &read, &n))
	if err != nil || got != "project-token" {
		t.Fatalf("token = %q err = %v", got, err)
	}
}

func TestRefusalIsNotRetriedAndNotAnOutage(t *testing.T) {
	var login, read, n atomic.Int32
	login.Store(http.StatusBadRequest)
	_, err := openbao.Token(t.Context(), server(t, &login, &read, &n))
	if !errors.Is(err, openbao.ErrRefused) || n.Load() != 1 {
		t.Errorf("err = %v after %d logins, want one refusal", err, n.Load())
	}
	if err != nil && strings.Contains(err.Error(), "secret detail") {
		t.Errorf("the response body reached the error: %v", err)
	}

	login.Store(0)
	read.Store(http.StatusForbidden)
	if _, err := openbao.Token(t.Context(), server(t, &login, &read, &n)); !errors.Is(err, openbao.ErrRefused) {
		t.Errorf("read: err = %v, want a refusal", err)
	}
}

func TestOutageIsRetriedAndNotARefusal(t *testing.T) {
	var login, read, n atomic.Int32
	login.Store(http.StatusServiceUnavailable)
	_, err := openbao.Token(t.Context(), server(t, &login, &read, &n))
	if err == nil || errors.Is(err, openbao.ErrRefused) || n.Load() != 3 {
		t.Errorf("err = %v after %d logins, want an outage after three", err, n.Load())
	}
}

func TestIncompleteConfigurationIsAnError(t *testing.T) {
	_, err := openbao.Token(t.Context(), openbao.Config{Addr: "https://bao", Role: "release", Path: "x"})
	if err == nil || errors.Is(err, openbao.ErrRefused) {
		t.Errorf("err = %v, want a configuration error", err)
	}
}
