// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

// Package git drives the git binary through os/exec.
//
// This is deliberately not go-git. GPG and SSH signing, credential handling and
// shallow-clone semantics have to be exactly what git does in the job image,
// and the only way to guarantee that is to run git itself.
package git

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// Field and record separators for log parsing. Both are control characters that
// cannot occur in a commit message.
const (
	fieldSep  = "\x1f"
	recordSep = "\x1e"
)

// RawCommit is what git log yields, before any Conventional Commits meaning is
// read into it.
type RawCommit struct {
	SHA         string
	ShortSHA    string
	AuthorName  string
	AuthorEmail string
	Message     string
}

// Repo is a working copy.
type Repo struct {
	dir string
	// secrets are masked out of every error and log line this package emits.
	secrets []string
	// credUser and credToken, when set, are handed to git through a
	// credential helper that reads them from the child's environment. Never
	// through the URL or the argument list: those are visible to every
	// process in the container, the environment only to the same user.
	credRemote, credUser, credToken string
	// extraEnv is added to every git command -- for GNUPGHOME, so that git's
	// own gpg child looks in the same private keyring this run imported into.
	extraEnv []string

	pushOptions []string
}

// SetEnv adds a variable to the environment of every following git command.
func (r *Repo) SetEnv(key, value string) { r.extraEnv = append(r.extraEnv, key+"="+value) }

// credentialEnv names the variables the helper reads.
const (
	credUserEnv  = "YASRT_CREDENTIAL_USERNAME"
	credTokenEnv = "YASRT_CREDENTIAL_PASSWORD"
)

// credentialHelper is a git credential helper as a shell function: git runs it
// with sh, and it answers with what the environment holds. The leading empty
// helper resets any helper configured elsewhere, so a stored credential of
// the machine's user cannot be picked instead.
const credentialHelper = "!f() { echo \"username=$" + credUserEnv + "\"; echo \"password=$" + credTokenEnv + "\"; }; f"

// UseCredential makes every following git command authenticate with user and
// token, and returns the form of remote, an HTTPS URL without credentials,
// for which that holds. The token is registered as a secret as well.
//
// GitLab's runner rewrites the host, and the repository's own URL, to one
// with the job token in it (url.<with token>.insteadOf), and credentials in a
// URL win over any helper. git applies the longest matching rule, so the
// returned URL is one character longer than the repository's, which git
// strips again, and run rewrites it to itself.
func (r *Repo) UseCredential(remote, user, token string) string {
	r.credRemote, r.credUser, r.credToken = strings.TrimRight(remote, "/")+"/", user, token
	if token != "" {
		r.AddSecret(token)
	}
	return r.credRemote
}

// Open verifies that dir is inside a work tree and returns its root.
func Open(dir string) (*Repo, error) {
	r := &Repo{dir: dir}
	out, err := r.run("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("not a git repository (%s): %w", dir, err)
	}
	r.dir = out
	return r, nil
}

// Dir is the repository root.
func (r *Repo) Dir() string { return r.dir }

// AddSecret registers a value that must never appear in output.
func (r *Repo) AddSecret(s string) {
	if s != "" {
		r.secrets = append(r.secrets, s)
	}
}

// Mask replaces registered secrets, and any credentials embedded in a URL, with
// a placeholder. Every error this package returns has already been through it.
func (r *Repo) Mask(s string) string {
	for _, sec := range r.secrets {
		s = strings.ReplaceAll(s, sec, "***")
	}
	return MaskURLCredentials(s)
}

// MaskURLCredentials rewrites https://user:secret@host as https://***@host.
func MaskURLCredentials(s string) string {
	var b strings.Builder
	rest := s
	for {
		i := strings.Index(rest, "://")
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:i+3])
		rest = rest[i+3:]

		at := strings.IndexByte(rest, '@')
		if at < 0 {
			b.WriteString(rest)
			return b.String()
		}
		// Only credentials when nothing space-like intervenes; otherwise this
		// is an ordinary URL followed by prose that happens to contain an @.
		if strings.ContainsAny(rest[:at], " \t\n/") {
			continue
		}
		b.WriteString("***")
		rest = rest[at:]
	}
}

func (r *Repo) run(args ...string) (string, error) {
	stdout, _, err := r.runFull(args...)
	return stdout, err
}

func (r *Repo) runFull(args ...string) (string, string, error) {
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", // never block a CI job on a credential prompt
		"GIT_ADVICE=0",
		"LC_ALL=C",
	)
	env = append(env, r.extraEnv...)
	if r.credToken != "" {
		args = append([]string{
			"-c", "credential.helper=",
			"-c", "credential.helper=" + credentialHelper,
			"-c", "url." + r.credRemote + ".insteadOf=" + r.credRemote,
		}, args...)
		env = append(env, credUserEnv+"="+r.credUser, credTokenEnv+"="+r.credToken)
	}
	cmd := exec.Command("git", args...)
	if r.dir != "" {
		cmd.Dir = r.dir
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	so := strings.TrimRight(stdout.String(), "\n")
	se := strings.TrimRight(stderr.String(), "\n")
	if err != nil {
		return so, se, fmt.Errorf("git %s: %w: %s",
			r.Mask(strings.Join(args, " ")), err, r.Mask(se))
	}
	return so, se, nil
}

// Run exposes an arbitrary git invocation, for probes that do not deserve their
// own method.
func (r *Repo) Run(args ...string) (string, error) { return r.run(args...) }

// IsShallow reports whether the clone has a truncated history. yasrt refuses to
// analyse one: a missing tag or a missing commit silently changes the answer.
func (r *Repo) IsShallow() (bool, error) {
	out, err := r.run("rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, err
	}
	return out == "true", nil
}

// HeadSHA returns the full object name of HEAD.
func (r *Repo) HeadSHA() (string, error) { return r.run("rev-parse", "HEAD") }

// ResolveSHA turns any revision into a full object name.
func (r *Repo) ResolveSHA(ref string) (string, error) { return r.run("rev-parse", ref+"^{commit}") }

// HasCommits reports whether the repository has any history at all.
func (r *Repo) HasCommits() bool {
	_, err := r.run("rev-parse", "--verify", "HEAD")
	return err == nil
}

// MergedTags lists tags reachable from ref: a tag on an unmerged branch is not
// a predecessor of this commit and must not be treated as one.
func (r *Repo) MergedTags(ref string) ([]string, error) {
	out, err := r.run("tag", "--merged", ref)
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// Subject is one commit's SHA and subject line.
type Subject struct{ SHA, Text, AuthorEmail string }

// Subjects lists the subject line of every commit reachable from ref, newest
// first: what the release commits a withdrawn tag left behind are read from.
func (r *Repo) Subjects(ref string) ([]Subject, error) {
	out, err := r.run("log", "--format=%H"+fieldSep+"%ae"+fieldSep+"%s", ref)
	if err != nil {
		return nil, err
	}
	var subjects []Subject
	for _, line := range splitLines(out) {
		sha, rest, ok := strings.Cut(line, fieldSep)
		if !ok {
			continue
		}
		if email, text, ok := strings.Cut(rest, fieldSep); ok {
			subjects = append(subjects, Subject{SHA: sha, Text: text, AuthorEmail: email})
		}
	}
	return subjects, nil
}

// AllTags lists every tag, used only to warn about foreign tag formats.
func (r *Repo) AllTags() ([]string, error) {
	out, err := r.run("tag", "--list")
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// TagsPointingAt lists tags on exactly this commit, which is how
// already-released is detected.
func (r *Repo) TagsPointingAt(ref string) ([]string, error) {
	out, err := r.run("tag", "--points-at", ref)
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// TagSHA resolves the commit a tag points at, dereferencing annotated tags.
func (r *Repo) TagSHA(tag string) (string, error) { return r.run("rev-list", "-n", "1", tag) }

// Log returns commits in from..to order, newest first. An empty from means the
// whole history, which is the no-tag case.
func (r *Repo) Log(from, to string) ([]RawCommit, error) {
	spec := to
	if from != "" {
		spec = from + ".." + to
	}
	format := strings.Join([]string{"%H", "%h", "%an", "%ae", "%B"}, fieldSep) + recordSep
	out, err := r.run("log", "--format="+format, spec)
	if err != nil {
		return nil, err
	}
	var commits []RawCommit
	for rec := range strings.SplitSeq(out, recordSep) {
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		f := strings.Split(rec, fieldSep)
		if len(f) < 5 {
			continue
		}
		commits = append(commits, RawCommit{
			SHA:         f[0],
			ShortSHA:    f[1],
			AuthorName:  f[2],
			AuthorEmail: f[3],
			Message:     strings.TrimRight(f[4], "\n"),
		})
	}
	return commits, nil
}

// ChangedPaths lists files touched in from..to. With no from, every tracked
// file counts as changed, because everything is new.
func (r *Repo) ChangedPaths(from, to string) ([]string, error) {
	if from == "" {
		out, err := r.run("ls-tree", "-r", "--name-only", to)
		if err != nil {
			return nil, err
		}
		return splitLines(out), nil
	}
	out, err := r.run("diff", "--name-only", from+".."+to)
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// RemoteTagSHA looks a tag up on the remote. It returns ok false when the
// remote has no such tag. This is the idempotency anchor of `yasrt release`.
func (r *Repo) RemoteTagSHA(remote, tag string) (sha string, ok bool, err error) {
	out, err := r.run("ls-remote", "--tags", remote, "refs/tags/"+tag, "refs/tags/"+tag+"^{}")
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(out) == "" {
		return "", false, nil
	}
	// Prefer the dereferenced line: for an annotated tag it names the commit.
	for _, ln := range splitLines(out) {
		f := strings.Fields(ln)
		if len(f) != 2 {
			continue
		}
		if strings.HasSuffix(f[1], "^{}") {
			return f[0], true, nil
		}
		sha = f[0]
	}
	return sha, sha != "", nil
}

// IsAncestor reports whether a is an ancestor of b. Used to tell "someone else
// pushed" apart from "our own release commit moved HEAD".
func (r *Repo) IsAncestor(a, b string) (bool, error) {
	_, _, err := r.runFull("merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	// git exits 1 for "not an ancestor" and something else for a real failure.
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, err
}

// CreateAnnotatedTag tags a specific commit. sign requests an OpenPGP
// signature; the caller decides whether that is allowed to fail.
func (r *Repo) CreateAnnotatedTag(name, message, sha string, sign bool) error {
	args := []string{"tag", "-a", "-m", message}
	if sign {
		args = append(args, "-s")
	}
	args = append(args, name, sha)
	_, err := r.run(args...)
	return err
}

// TagExistsLocally reports whether the tag is already present in the work tree.
func (r *Repo) TagExistsLocally(name string) bool {
	_, err := r.run("rev-parse", "--verify", "refs/tags/"+name)
	return err == nil
}

// DeleteLocalTag removes a tag locally. Used to recover from a half-made tag
// before retrying, never to remove a tag that was already pushed.
func (r *Repo) DeleteLocalTag(name string) error {
	_, err := r.run("tag", "-d", name)
	return err
}

// SetPushOptions sends options with every following push (git push -o).
func (r *Repo) SetPushOptions(options ...string) { r.pushOptions = options }

// Push sends refspecs to a remote.
func (r *Repo) Push(remote string, refspecs ...string) error {
	args := []string{"push"}
	for _, o := range r.pushOptions {
		args = append(args, "-o", o)
	}
	args = append(args, remote)
	_, err := r.run(append(args, refspecs...)...)
	return err
}

// FetchRef fetches one ref from a remote and returns the commit it resolved
// to. Used when a push was rejected: the branch has moved on, and what it
// moved to is the base the release commit has to be rebuilt on.
func (r *Repo) FetchRef(remote, ref string) (string, error) {
	if _, err := r.run("fetch", "--quiet", remote, ref); err != nil {
		return "", err
	}
	return r.run("rev-parse", "FETCH_HEAD")
}

// FetchTags brings the remote's tags into the local repository. A CI checkout
// is taken when the pipeline starts; a tag that a sibling pipeline published in
// the meantime is not in it, and that tag is exactly what `release` has to see
// before it can renumber.
func (r *Repo) FetchTags(remote string) error {
	_, err := r.run("fetch", "--quiet", "--tags", remote)
	return err
}

// ResetHard moves HEAD and the work tree to a commit.
func (r *Repo) ResetHard(sha string) error {
	_, err := r.run("reset", "--quiet", "--hard", sha)
	return err
}

// IsRejectedPush reports whether a push failed because the remote branch had
// moved on -- the one failure that is worth a second attempt from a fresh base.
func IsRejectedPush(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "fetch first") ||
		strings.Contains(msg, "[rejected]") ||
		strings.Contains(msg, "cannot lock ref")
}

// Config sets a repository-local git configuration value.
func (r *Repo) Config(key, value string) error {
	_, err := r.run("config", "--local", key, value)
	return err
}

// Add stages paths. Paths that do not exist are skipped rather than failing:
// an asset list may legitimately name a file this release did not touch.
func (r *Repo) Add(paths ...string) error {
	var present []string
	for _, p := range paths {
		// Globs, because the plugin this replaces accepts them and a
		// repository listing docs/*.md would otherwise stage nothing and
		// commit nothing, silently.
		matches, err := doublestar.Glob(os.DirFS(r.dir), p)
		if err == nil && len(matches) > 0 {
			present = append(present, matches...)
			continue
		}
		if _, err := os.Stat(filepath.Join(r.dir, p)); err == nil {
			present = append(present, p)
		}
	}
	if len(present) == 0 {
		return nil
	}
	_, err := r.run(append([]string{"add", "--"}, present...)...)
	return err
}

// HasStagedChanges reports whether anything is staged for commit.
func (r *Repo) HasStagedChanges() (bool, error) {
	_, _, err := r.runFull("diff", "--cached", "--quiet")
	if err == nil {
		return false, nil
	}
	if _, ok := errors.AsType[*exec.ExitError](err); ok || strings.Contains(err.Error(), "exit status 1") {
		return true, nil
	}
	return false, err
}

// Commit records the staged tree. author, when set, must be in
// "Name <email>" form.
func (r *Repo) Commit(message, author string, sign bool) error {
	args := []string{"commit", "-m", message}
	if author != "" {
		args = append(args, "--author", author)
	}
	if sign {
		args = append(args, "-S")
	}
	_, err := r.run(args...)
	return err
}

// RemoteURL returns the configured URL of a remote.
func (r *Repo) RemoteURL(remote string) (string, error) {
	return r.run("remote", "get-url", remote)
}

// SetRemoteURL rewrites a remote's URL, which is how the job token is injected
// for a push. The value is registered as a secret first.
func (r *Repo) SetRemoteURL(remote, url string) error {
	_, err := r.run("remote", "set-url", remote, url)
	return err
}

// CurrentBranch returns the checked-out branch, or an error in detached HEAD.
func (r *Repo) CurrentBranch() (string, error) {
	out, err := r.run("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	if out == "HEAD" {
		return "", errors.New("detached HEAD: no branch to push to")
	}
	return out, nil
}

func splitLines(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	for ln := range strings.SplitSeq(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}
