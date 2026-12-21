// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ohartwig/yasrt/internal/forge"
	"github.com/ohartwig/yasrt/internal/openbao"
)

// pushTokenEnv holds a push token directly; with it OpenBao is not asked.
const pushTokenEnv = "YASRT_PUSH_TOKEN"

func openbaoConfig(env forge.Getenv) openbao.Config {
	return openbao.Config{
		Addr:      env("YASRT_OPENBAO_ADDR"),
		AuthMount: env("YASRT_OPENBAO_AUTH_MOUNT"),
		Role:      env("YASRT_OPENBAO_ROLE"),
		IDToken:   env("YASRT_OPENBAO_ID_TOKEN"),
		Path:      env("YASRT_OPENBAO_PUSH_TOKEN_PATH"),
	}
}

// pushToken returns the token that creates the tag, the release commit and
// the release, or "" when the CI token does. Which one it is, is always
// logged: it decides whose rights the push needs.
//
// Only a refusal falls back to the CI token -- there is no role for this
// project, and none will appear on a retry. OpenBao being unreachable is an
// error instead: nothing has been written yet, and a retry of the job is
// better than a push under the wrong identity.
func pushToken(ctx context.Context, env forge.Getenv, log *slog.Logger) (string, error) {
	if t := env(pushTokenEnv); t != "" {
		log.Info("pushing the release with the token from " + pushTokenEnv)
		return t, nil
	}
	c := openbaoConfig(env)
	if !c.Enabled() {
		log.Info("pushing the release with the CI token: no push token is configured, so whoever started this pipeline must be allowed to create the tag")
		return "", nil
	}
	t, err := openbao.Token(ctx, c)
	if errors.Is(err, openbao.ErrRefused) {
		log.Warn("FALLBACK: pushing the release with the CI token, because OpenBao has no push token for this project; whoever started this pipeline must be allowed to create the tag",
			"role", c.Role, "path", c.Path, "err", err)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	log.Info("pushing the release with the project token from OpenBao", "role", c.Role, "path", c.Path)
	return t, nil
}
