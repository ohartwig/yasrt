// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package release_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pushOptionsOf records the push options every push to the bare repository
// arrives with, one line per push.
func (s *scenario) pushOptionsOf(t *testing.T) func() string {
	t.Helper()
	bare := s.tr.Git("remote", "get-url", "origin")
	s.tr.Git("--git-dir", bare, "config", "receive.advertisePushOptions", "true")
	log := filepath.Join(t.TempDir(), "options")
	hook := "#!/bin/sh\necho \"$GIT_PUSH_OPTION_COUNT $GIT_PUSH_OPTION_0 $GIT_PUSH_OPTION_1\" >> '" + log + "'\n"
	if err := os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() string { b, _ := os.ReadFile(log); return string(b) }
}

// A push with a project access token starts pipelines, one with the job token
// does not. Both writes of a release must therefore ask GitLab for none.
func TestPushTokenStartsNoPipeline(t *testing.T) {
	s := setup(t, "product: image\n")
	options := s.pushOptionsOf(t)
	o := s.opts()
	o.PushToken = "project-token"
	run(t, o)
	want := "2 ci.no_pipeline ci.skip\n"
	if got := options(); got != want+want {
		t.Errorf("push options = %q, want the tag and the release commit to carry %q", got, want)
	}
}

func TestJobTokenPushSendsNoOptions(t *testing.T) {
	s := setup(t, "product: image\n")
	options := s.pushOptionsOf(t)
	run(t, s.opts())
	if got := options(); strings.Contains(got, "ci.") {
		t.Errorf("push options = %q", got)
	}
}

func TestTagNamesWhoCausedTheRelease(t *testing.T) {
	s := setup(t, "product: image\n")
	o := s.opts()
	o.Actor, o.Pipeline = "review-bot", "https://git/x/-/pipelines/7"
	run(t, o)
	got := s.tr.Git("for-each-ref", "--format=%(contents)", "refs/tags/"+s.res.Tag)
	want := s.res.Tag + "\n\nReleased-by: review-bot\nPipeline: https://git/x/-/pipelines/7"
	if strings.TrimSpace(got) != want {
		t.Errorf("tag message = %q, want %q", got, want)
	}
}
