// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package forge_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ohartwig/yasrt/internal/forge"
)

func envOf(m map[string]string) forge.Getenv {
	return func(k string) string { return m[k] }
}

func TestDetect(t *testing.T) {
	t.Run("gitlab", func(t *testing.T) {
		e, ok := forge.Detect(envOf(map[string]string{
			"GITLAB_CI": "true", "CI_API_V4_URL": "https://git.example/api/v4",
			"CI_PROJECT_ID": "42", "CI_PROJECT_URL": "https://git.example/a/b",
			"CI_JOB_TOKEN": "t", "CI_COMMIT_BRANCH": "main", "CI_DEFAULT_BRANCH": "main",
		}))
		if !ok || e.Kind != forge.GitLab {
			t.Fatalf("kind = %q ok = %v", e.Kind, ok)
		}
		if e.Repo != "42" || e.ProjectURL != "https://git.example/a/b" {
			t.Errorf("env = %+v", e)
		}
	})

	t.Run("github", func(t *testing.T) {
		e, ok := forge.Detect(envOf(map[string]string{
			"GITHUB_ACTIONS": "true", "GITHUB_SERVER_URL": "https://github.com",
			"GITHUB_REPOSITORY": "acme/widget", "GITHUB_TOKEN": "t",
			"GITHUB_REF": "refs/heads/main",
		}))
		if !ok || e.Kind != forge.GitHub {
			t.Fatalf("kind = %q", e.Kind)
		}
		if e.APIURL != "https://api.github.com" {
			t.Errorf("api = %q", e.APIURL)
		}
		if e.ProjectURL != "https://github.com/acme/widget" || e.Branch != "main" {
			t.Errorf("env = %+v", e)
		}
	})

	// Forgejo's runner sets GITHUB_* for compatibility. Detecting it as GitHub
	// would send the release to api.github.com with a token that does not
	// belong there, so the server URL decides.
	t.Run("forgejo is not github", func(t *testing.T) {
		e, ok := forge.Detect(envOf(map[string]string{
			"GITHUB_ACTIONS": "true", "GITHUB_SERVER_URL": "https://code.example.org",
			"GITHUB_REPOSITORY": "acme/widget", "GITHUB_TOKEN": "t",
		}))
		if !ok || e.Kind != forge.Forgejo {
			t.Fatalf("kind = %q, want forgejo", e.Kind)
		}
		if e.APIURL != "https://code.example.org/api/v1" {
			t.Errorf("api = %q", e.APIURL)
		}
	})

	t.Run("forgejo by its own marker", func(t *testing.T) {
		e, _ := forge.Detect(envOf(map[string]string{
			"FORGEJO_ACTIONS": "true", "GITHUB_REPOSITORY": "a/b",
			"GITHUB_SERVER_URL": "https://github.com", "FORGEJO_TOKEN": "t",
		}))
		if e.Kind != forge.Forgejo {
			t.Errorf("kind = %q", e.Kind)
		}
	})

	t.Run("nothing", func(t *testing.T) {
		if _, ok := forge.Detect(envOf(map[string]string{})); ok {
			t.Error("no CI markers should detect nothing")
		}
	})

	// A tag build is not on a branch, and saying otherwise would make a
	// prerelease or maintenance branch match by accident.
	t.Run("a tag ref yields no branch", func(t *testing.T) {
		e, _ := forge.Detect(envOf(map[string]string{
			"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "a/b",
			"GITHUB_REF": "refs/tags/v1.0.0", "GITHUB_TOKEN": "t",
		}))
		if e.Branch != "" {
			t.Errorf("branch = %q", e.Branch)
		}
	})
}

func TestURLShapes(t *testing.T) {
	for _, tc := range []struct {
		kind       forge.Kind
		wantChange string
	}{
		{forge.GitLab, "https://h/a/b/merge_requests/7"},
		{forge.GitHub, "https://h/a/b/pull/7"},
		{forge.Forgejo, "https://h/a/b/pulls/7"},
	} {
		u := forge.URLs{Kind: tc.kind, Base: "https://h/a/b"}
		if got := u.Change("7"); got != tc.wantChange {
			t.Errorf("%s change = %q, want %q", tc.kind, got, tc.wantChange)
		}
		// These are the same everywhere.
		if got := u.Commit("abc"); got != "https://h/a/b/commit/abc" {
			t.Errorf("%s commit = %q", tc.kind, got)
		}
		if got := u.Compare("1.0.0", "1.1.0"); got != "https://h/a/b/compare/1.0.0...1.1.0" {
			t.Errorf("%s compare = %q", tc.kind, got)
		}
		if got := u.Issue("7"); got != "https://h/a/b/issues/7" {
			t.Errorf("%s issue = %q", tc.kind, got)
		}
	}
	// Without a base there is nothing to link to, and a half-built URL would
	// be worse than plain text.
	if got := (forge.URLs{Kind: forge.GitHub}).Commit("abc"); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestPushCredential(t *testing.T) {
	for kind, want := range map[forge.Kind][2]string{
		forge.GitLab:  {"gitlab-ci-token", "tok"},
		forge.GitHub:  {"x-access-token", "tok"},
		forge.Forgejo: {"tok", "x-oauth-basic"},
	} {
		if u, p := forge.PushCredential(kind, "tok"); u != want[0] || p != want[1] {
			t.Errorf("%s = %q/%q, want %q/%q", kind, u, p, want[0], want[1])
		}
	}
}

// One server per platform, answering the endpoint that platform actually has.
func clientFor(t *testing.T, kind forge.Kind, h http.HandlerFunc) forge.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	api := srv.URL + "/api/v4"
	repo := "42"
	if kind != forge.GitLab {
		api = srv.URL
		repo = "acme/widget"
	}
	c, _, err := forge.New(forge.Environment{
		Kind: kind, APIURL: api, Repo: repo, Token: "tok",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCreateReleaseSpeaksEachAPI(t *testing.T) {
	for _, tc := range []struct {
		kind           forge.Kind
		wantPath       string
		wantAuthHeader string
		wantAuthValue  string
		bodyField      string
	}{
		{forge.GitLab, "/api/v4/projects/42/releases", "Job-Token", "tok", "description"},
		{forge.GitHub, "/repos/acme/widget/releases", "Authorization", "Bearer tok", "body"},
		{forge.Forgejo, "/repos/acme/widget/releases", "Authorization", "token tok", "body"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			var gotPath, gotAuth string
			var body map[string]any
			c := clientFor(t, tc.kind, func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotAuth = r.Header.Get(tc.wantAuthHeader)
				b, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(b, &body)
				io.WriteString(w, `{"tag_name":"1.1.0","html_url":"https://h/r/1.1.0","_links":{"self":"https://h/r/1.1.0"}}`)
			})
			rel, err := c.CreateRelease(context.Background(), "1.1.0", "1.1.0", "the notes")
			if err != nil {
				t.Fatal(err)
			}
			if gotPath != tc.wantPath {
				t.Errorf("path = %q, want %q", gotPath, tc.wantPath)
			}
			if gotAuth != tc.wantAuthValue {
				t.Errorf("%s = %q, want %q", tc.wantAuthHeader, gotAuth, tc.wantAuthValue)
			}
			if body[tc.bodyField] != "the notes" {
				t.Errorf("the notes must travel in %q; body = %+v", tc.bodyField, body)
			}
			if rel.URL == "" {
				t.Error("the release URL should be read back")
			}
		})
	}
}

func TestMissingReleaseIsNotAnError(t *testing.T) {
	for _, kind := range forge.Kinds() {
		c := clientFor(t, kind, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		})
		rel, ok, err := c.GetRelease(context.Background(), "1.1.0")
		if err != nil {
			t.Errorf("%s: a missing release is the normal case: %v", kind, err)
		}
		if ok || rel != nil {
			t.Errorf("%s: ok=%v rel=%+v", kind, ok, rel)
		}
	}
}

// Only GitLab models a bare URL as a release asset. The others must say so
// rather than silently dropping the links.
func TestLinkSupportIsStated(t *testing.T) {
	for _, kind := range forge.Kinds() {
		c := clientFor(t, kind, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		})
		links := []forge.Link{{Name: "binary", URL: "https://example/x"}}
		err := c.AddLinks(context.Background(), "1.1.0", links)
		if kind == forge.GitLab {
			if !c.SupportsLinks() || err != nil {
				t.Errorf("gitlab should attach links: %v", err)
			}
			continue
		}
		if c.SupportsLinks() {
			t.Errorf("%s has no link endpoint", kind)
		}
		if err == nil || !strings.Contains(err.Error(), "release body") {
			t.Errorf("%s should say where the links went instead: %v", kind, err)
		}
	}
}

func TestLinksAsMarkdown(t *testing.T) {
	out := forge.LinksAsMarkdown([]forge.Link{
		{Name: "binary", URL: "https://example/x"},
		{Name: "sums", URL: "https://example/s"},
	})
	if !strings.Contains(out, "* [binary](https://example/x)") || !strings.Contains(out, "### Assets") {
		t.Errorf("got %q", out)
	}
	if forge.LinksAsMarkdown(nil) != "" {
		t.Error("nothing to render for no links")
	}
}

func TestTriggerSupport(t *testing.T) {
	for _, kind := range forge.Kinds() {
		c := clientFor(t, kind, func(w http.ResponseWriter, r *http.Request) {})
		want := kind == forge.GitLab
		if c.SupportsTriggers() != want {
			t.Errorf("%s triggers = %v, want %v", kind, c.SupportsTriggers(), want)
		}
	}
}

// A tag pushed seconds earlier is not always visible to the trigger endpoint
// yet; that one answer is waited out, anything else is returned at once.
func TestTriggerWaitsForAFreshRef(t *testing.T) {
	forge.TriggerRefBackoff = time.Millisecond
	t.Cleanup(func() { forge.TriggerRefBackoff = 5 * time.Second })
	var calls atomic.Int32
	c := clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"message":{"base":["Reference not found"]}}`)
			return
		}
		io.WriteString(w, `{"id":7,"web_url":"https://git/p/-/pipelines/7"}`)
	})
	tr := c.(interface {
		TriggerPipeline(context.Context, string, string, map[string]string, string) (string, error)
	})
	url, err := tr.TriggerPipeline(t.Context(), "acme/widget", "1.2.3", nil, "")
	if err != nil || url == "" {
		t.Fatalf("trigger after two misses: %q, %v", url, err)
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want 3", calls.Load())
	}
	// Any other 400 is not waited out.
	calls.Store(0)
	c = clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message":{"base":["token is missing"]}}`)
	})
	tr = c.(interface {
		TriggerPipeline(context.Context, string, string, map[string]string, string) (string, error)
	})
	if _, err := tr.TriggerPipeline(t.Context(), "acme/widget", "1.2.3", nil, ""); err == nil || calls.Load() != 1 {
		t.Errorf("other 400s must fail at once: err=%v calls=%d", err, calls.Load())
	}
}

func TestExplicitKindOverridesDetection(t *testing.T) {
	e := forge.Environment{Kind: forge.GitLab, APIURL: "https://x", Repo: "a/b", Token: "t"}
	c, _, err := forge.New(e, "forgejo")
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind() != forge.Forgejo {
		t.Errorf("kind = %q", c.Kind())
	}
	if _, _, err := forge.New(e, "bitbucket"); err == nil {
		t.Error("an unknown forge should be rejected by name")
	}
}

func TestIncompleteEnvironmentIsReported(t *testing.T) {
	_, _, err := forge.New(forge.Environment{Kind: forge.GitHub, APIURL: "https://x"}, "")
	if err == nil || !strings.Contains(err.Error(), "repo=") {
		t.Errorf("the error should say what is missing: %v", err)
	}
}

func TestUploadAssetSpeaksEachAPI(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "yasrt.tar.gz")
	if err := os.WriteFile(file, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	up := forge.Upload{Name: "yasrt.tar.gz", Path: file, Package: "yasrt", Version: "1.1.0"}

	t.Run("gitlab puts the file into the generic registry and links it", func(t *testing.T) {
		var gotMethod, gotPath, gotCT, gotBody string
		c := clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotCT = r.Method, r.URL.Path, r.Header.Get("Content-Type")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			if r.Header.Get("Job-Token") != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusCreated)
		})
		l, err := c.UploadAsset(context.Background(), nil, up)
		if err != nil {
			t.Fatal(err)
		}
		if gotMethod != http.MethodPut || gotPath != "/api/v4/projects/42/packages/generic/yasrt/1.1.0/yasrt.tar.gz" {
			t.Errorf("%s %s", gotMethod, gotPath)
		}
		if gotCT != "application/octet-stream" || gotBody != "payload" {
			t.Errorf("content-type %q body %q", gotCT, gotBody)
		}
		if !strings.HasSuffix(l.URL, gotPath) || l.LinkType != "package" || l.Name != "yasrt.tar.gz" {
			t.Errorf("link = %+v", l)
		}
	})

	t.Run("gitlab defaults the package name", func(t *testing.T) {
		var gotPath string
		c := clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusCreated)
		})
		u := up
		u.Package = ""
		u.LinkType = "other"
		l, err := c.UploadAsset(context.Background(), nil, u)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotPath, "/generic/release/1.1.0/") || l.LinkType != "other" {
			t.Errorf("path %s link %+v", gotPath, l)
		}
	})

	t.Run("github posts the raw body to the upload host", func(t *testing.T) {
		var gotPath, gotCT, gotBody, gotName string
		uploads := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotCT, gotName = r.URL.Path, r.Header.Get("Content-Type"), r.URL.Query().Get("name")
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"browser_download_url":"https://dl/yasrt.tar.gz"}`)
		}))
		t.Cleanup(uploads.Close)
		c := clientFor(t, forge.GitHub, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("the API host must not see the upload: %s", r.URL.Path)
		})
		rel := &forge.Release{ID: 7, UploadURL: uploads.URL + "/repos/acme/widget/releases/7/assets"}
		l, err := c.UploadAsset(context.Background(), rel, up)
		if err != nil {
			t.Fatal(err)
		}
		if gotPath != "/repos/acme/widget/releases/7/assets" || gotName != "yasrt.tar.gz" {
			t.Errorf("path %s name %s", gotPath, gotName)
		}
		if gotCT != "application/octet-stream" || gotBody != "payload" {
			t.Errorf("content-type %q body %q", gotCT, gotBody)
		}
		if l.URL != "https://dl/yasrt.tar.gz" {
			t.Errorf("link = %+v", l)
		}
	})

	t.Run("forgejo posts a multipart form on the api host", func(t *testing.T) {
		var gotPath, gotField, gotBody string
		c := clientFor(t, forge.Forgejo, func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for field, fhs := range r.MultipartForm.File {
				gotField = field
				f, _ := fhs[0].Open()
				b, _ := io.ReadAll(f)
				gotBody = string(b)
			}
			io.WriteString(w, `{"browser_download_url":"https://dl/yasrt.tar.gz"}`)
		})
		rel := &forge.Release{ID: 9}
		l, err := c.UploadAsset(context.Background(), rel, up)
		if err != nil {
			t.Fatal(err)
		}
		if gotPath != "/repos/acme/widget/releases/9/assets" || gotField != "attachment" || gotBody != "payload" {
			t.Errorf("path %s field %s body %q", gotPath, gotField, gotBody)
		}
		if l.URL != "https://dl/yasrt.tar.gz" {
			t.Errorf("link = %+v", l)
		}
	})

	t.Run("failures are reported with the file name", func(t *testing.T) {
		c := clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"403 Forbidden"}`)
		})
		_, err := c.UploadAsset(context.Background(), nil, up)
		if err == nil || !strings.Contains(err.Error(), "yasrt.tar.gz") || !strings.Contains(err.Error(), "403") {
			t.Errorf("err = %v", err)
		}
		missing := up
		missing.Path = filepath.Join(dir, "absent")
		if _, err := c.UploadAsset(context.Background(), nil, missing); err == nil {
			t.Error("a missing file must be an error")
		}
		isDir := up
		isDir.Path = dir
		if _, err := c.UploadAsset(context.Background(), nil, isDir); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Errorf("a directory must be refused: %v", err)
		}
		gh := clientFor(t, forge.GitHub, func(w http.ResponseWriter, r *http.Request) {})
		if _, err := gh.UploadAsset(context.Background(), nil, up); err == nil {
			t.Error("github needs the created release")
		}
		if _, err := gh.UploadAsset(context.Background(), &forge.Release{ID: 1}, up); err == nil {
			t.Error("github needs the upload URL")
		}
	})
}

func TestGitHubReleaseCarriesIDAndUploadURL(t *testing.T) {
	c := clientFor(t, forge.GitHub, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":123,"tag_name":"1.0.0","html_url":"https://gh/r/1.0.0",`+
			`"upload_url":"https://uploads.github.com/repos/acme/widget/releases/123/assets{?name,label}"}`)
	})
	rel, ok, err := c.GetRelease(context.Background(), "1.0.0")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if rel.ID != 123 || rel.UploadURL != "https://uploads.github.com/repos/acme/widget/releases/123/assets" {
		t.Errorf("rel = %+v", rel)
	}
}

func TestTriggerPipelinePostsToTheTargetProject(t *testing.T) {
	var gotPath string
	var body map[string]any
	c := clientFor(t, forge.GitLab, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath() // the project path must stay encoded
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		io.WriteString(w, `{"id":5,"web_url":"https://h/p/-/pipelines/5"}`)
	})
	tr, ok := c.(interface {
		TriggerPipeline(context.Context, string, string, map[string]string, string) (string, error)
	})
	if !ok {
		t.Fatal("gitlab client should trigger pipelines")
	}
	u, err := tr.TriggerPipeline(context.Background(), "devops/renovate", "main", map[string]string{"X": "1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v4/projects/devops%2Frenovate/trigger/pipeline" || u != "https://h/p/-/pipelines/5" {
		t.Errorf("path %s url %s", gotPath, u)
	}
	if body["ref"] != "main" {
		t.Errorf("body = %+v", body)
	}
	if body["token"] == "" || body["token"] == "glptt-x" {
		t.Errorf("without a trigger token the job token goes in the body: %v", body["token"])
	}
	// A trigger token of the target project replaces the job token: the
	// pipeline then runs as the token's owner, whoever started this job.
	if _, err := tr.TriggerPipeline(context.Background(), "devops/renovate", "main", nil, "glptt-x"); err != nil {
		t.Fatal(err)
	}
	if body["token"] != "glptt-x" {
		t.Errorf("the trigger token must go in the body: %v", body["token"])
	}
}

func TestParseKindAndErrors(t *testing.T) {
	for in, want := range map[string]forge.Kind{"GitLab": forge.GitLab, "github": forge.GitHub, "gitea": forge.Forgejo, "forgejo": forge.Forgejo} {
		if got, err := forge.ParseKind(in); err != nil || got != want {
			t.Errorf("ParseKind(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := forge.ParseKind("bitbucket"); err == nil {
		t.Error("bitbucket is not supported")
	}
	e := &forge.APIError{Status: 502, Method: "POST", Path: "/x", Body: strings.Repeat("y", 500)}
	if s := e.Error(); !strings.Contains(s, "502") || !strings.HasSuffix(s, "…") || !e.Retryable() {
		t.Errorf("error = %q", s)
	}
}

// A create that took effect but answered with a server error is not retried
// into a duplicate: the release is read back instead.
func TestCreateReleaseReadsBackAfterAnAmbiguousFailure(t *testing.T) {
	for _, kind := range forge.Kinds() {
		t.Run(string(kind), func(t *testing.T) {
			var posts, gets int
			c := clientFor(t, kind, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					posts++
					// It was created -- and then the connection went bad.
					w.WriteHeader(http.StatusBadGateway)
				case http.MethodGet:
					gets++
					if gets == 1 && posts == 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					io.WriteString(w, `{"id":3,"tag_name":"1.1.0","html_url":"https://h/r/1.1.0","_links":{"self":"https://h/r/1.1.0"}}`)
				}
			})
			rel, err := c.CreateRelease(context.Background(), "1.1.0", "1.1.0", "notes")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if posts != 1 {
				t.Errorf("posts = %d, want exactly one create attempt", posts)
			}
			if rel == nil || rel.TagName != "1.1.0" {
				t.Errorf("rel = %+v", rel)
			}
		})
	}
}

// GitLab checks the protected tag when the release is created and when a link
// is added to it, so both go out with the push token. A trigger accepts no
// access token, and an upload needs none.
func TestGitLabPushTokenWritesTheReleaseOnly(t *testing.T) {
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if strings.Contains(r.URL.Path, "/packages/generic/") {
			kind = "upload"
		}
		seen[r.Method+" "+kind] = r.Header.Get("JOB-TOKEN") + "|" + r.Header.Get("PRIVATE-TOKEN")
		if kind == "pipeline" {
			b, _ := io.ReadAll(r.Body)
			seen["trigger body"] = string(b)
		}
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	c, _, err := forge.New(forge.Environment{Kind: forge.GitLab, APIURL: srv.URL, Repo: "42",
		Token: "job", PushToken: "project"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := c.CreateRelease(ctx, "1.0.0", "1.0.0", "notes"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddLinks(ctx, "1.0.0", []forge.Link{{Name: "a", URL: "https://x"}}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadAsset(ctx, nil, forge.Upload{Name: "a", Path: file, Version: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	tr := c.(interface {
		TriggerPipeline(context.Context, string, string, map[string]string, string) (string, error)
	})
	if _, err := tr.TriggerPipeline(ctx, "7", "main", nil, ""); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"POST releases": "|project", "POST links": "|project", "PUT upload": "job|",
	} {
		if seen[k] != want {
			t.Errorf("%s used %q, want %q", k, seen[k], want)
		}
	}
	if !strings.Contains(seen["trigger body"], `"token":"job"`) {
		t.Errorf("trigger body = %s", seen["trigger body"])
	}
}
