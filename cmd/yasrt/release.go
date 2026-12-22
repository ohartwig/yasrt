// SPDX-FileCopyrightText: 2026 Kai Ole Hartwig
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/ohartwig/yasrt/internal/analyze"
	"github.com/ohartwig/yasrt/internal/config"
	"github.com/ohartwig/yasrt/internal/forge"
	"github.com/ohartwig/yasrt/internal/git"
	"github.com/ohartwig/yasrt/internal/output"
	"github.com/ohartwig/yasrt/internal/release"
	"github.com/ohartwig/yasrt/internal/semver"
)

func cmdRelease(args []string) error {
	var (
		common     commonFlags
		input      string
		reportPath string
		remote     string
		branch     string
		gpgVar     string
		forgeKind  string
		dryRun     bool
		dir        string
		onConflict string
	)
	fs := flag.NewFlagSet("yasrt release", flag.ContinueOnError)
	common.register(fs)
	fs.StringVar(&input, "input", ".release.env", "dotenv file produced by `yasrt next`")
	fs.StringVar(&reportPath, "report", "release-report.json", "where to write the run report")
	fs.StringVar(&remote, "remote", "origin", "git remote to push to")
	fs.StringVar(&branch, "branch", "", "branch for the release commit; taken from the CI environment when empty")
	fs.StringVar(&gpgVar, "gpg-key-var", "GPG_SEM_REL_B64", "environment variable holding the base64 signing key")
	fs.StringVar(&forgeKind, "forge", os.Getenv("YASRT_FORGE"),
		"gitlab, github or forgejo; detected from the CI environment when empty")
	fs.BoolVar(&dryRun, "dry-run", false, "render everything, write nothing")
	fs.StringVar(&onConflict, "on-tag-conflict", cmp.Or(os.Getenv("YASRT_ON_TAG_CONFLICT"), string(release.TagConflictFail)),
		"fail or renumber: what to do when the tag already exists on another commit because a sibling pipeline released first. "+
			"renumber analyses the same commit again against the remote's tags and releases the next number, or nothing; "+
			"only for repositories whose artefact is built from the tag")
	fs.StringVar(&dir, "dir", ".", "repository directory")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "yasrt release — publish the release decided by `yasrt next`.\n\n")
		fs.PrintDefaults()
	}
	if err := parse(fs, args); err != nil {
		return err
	}
	policy := release.TagConflictPolicy(onConflict)
	if policy != release.TagConflictFail && policy != release.TagConflictRenumber {
		return codeErr(exitUsage, "--on-tag-conflict must be fail or renumber, not %q", onConflict)
	}

	env, detected := forge.Detect(forge.OSGetenv)
	token := env.Token
	log := common.logger(token, os.Getenv(gpgVar))
	if !detected && forgeKind == "" {
		log.Warn("no CI environment recognised; pass --forge to say where this release is published")
	}

	cfg, err := config.LoadLayered(common.layers(), common.config)
	if err != nil {
		return err
	}
	repo, err := git.Open(dir)
	if err != nil {
		return err
	}

	// The branch being built, not the default branch: a maintenance release
	// on 1.x must put its changelog commit on 1.x.
	if branch == "" {
		branch = cmp.Or(env.Branch, env.DefaultBranch)
	}

	res, err := loadResult(repo, cfg, input, log)
	if err != nil {
		return err
	}

	// Only for a release that will be written: a token nobody uses is one too
	// many.
	if res.Releasing() && !dryRun {
		if env.PushToken, err = pushToken(context.Background(), forge.OSGetenv, log); err != nil {
			return err
		}
		log = common.logger(token, env.PushToken, os.Getenv(gpgVar))
	}

	client, env, err := forge.New(env, forgeKind)
	if err != nil {
		log.Warn("no forge credentials in the environment; skipping the publishing steps", "err", err)
		client = nil
	} else {
		log.Info("publishing to", "forge", string(client.Kind()), "repo", env.Repo)
	}
	urls := forge.URLs{Kind: env.Kind, Base: env.ProjectURL}

	rep, runErr := release.Run(context.Background(), release.Options{
		Repo:      repo,
		Config:    cfg,
		Result:    res,
		Forge:     client,
		URLs:      urls,
		Remote:    remote,
		Branch:    branch,
		Token:     token,
		PushToken: env.PushToken,
		Actor:     env.Actor,
		Pipeline:  env.PipelineURL,
		GPGKeyB64: os.Getenv(gpgVar),
		DryRun:    dryRun,
		Log:       log,

		OnTagConflict: policy,
	})

	// The report is written even on failure: it is how a human sees how far the
	// run got before it stopped.
	if reportPath != "" && rep != nil && !dryRun {
		if err := release.WriteReport(reportPath, rep); err != nil {
			log.Warn("could not write the report", "path", reportPath, "err", err)
		}
	}
	if runErr != nil {
		return runErr
	}

	if common.json {
		return release.WriteReport("/dev/stdout", rep)
	}
	if rep.Skipped != "" {
		fmt.Printf("skip: %s\n", rep.Skipped)
		return nil
	}
	fmt.Printf("released %s as %s\n", rep.Version, rep.Tag)
	if !rep.Signed && cfg.ReleaseCommit.Sign == config.SignAuto {
		fmt.Fprintf(os.Stderr, "warning: %s is unsigned: sign is auto and $%s held no signing key\n", rep.Tag, gpgVar)
	}
	if rep.ReleaseURL != "" {
		fmt.Println(rep.ReleaseURL)
	}
	return nil
}

// loadResult reconstructs the analysis. The version, tag and commit come from
// the handshake written by `next`, because that is what the build used; the
// commit range is re-read from git, because the notes cannot be carried in a
// dotenv file.
func loadResult(repo *git.Repo, cfg *config.Config, input string, log *slog.Logger) (*analyze.Result, error) {
	env, fromFile := readHandshake(input, log)

	opts := analyze.Options{IgnoreExistingTag: true}
	if c := env[output.KeyCommit]; c != "" {
		opts.Ref = c
	}
	res, err := analyze.Run(repo, cfg, opts, log)
	if err != nil {
		return nil, err
	}

	if len(env) == 0 {
		log.Warn("no handshake from `yasrt next` found; analysing afresh. " +
			"The result may differ from what the build job used.")
		return res, nil
	}

	status := analyze.Status(env[output.KeyStatus])
	if status == "" {
		status = res.Status
	}
	res.Status = status

	if v := env[output.KeyVersion]; v != "" {
		parsed, err := semver.Parse(v)
		if err != nil {
			return nil, fmt.Errorf("%s in the handshake: %w", output.KeyVersion, err)
		}
		res.Version = parsed
	}
	if t := env[output.KeyTag]; t != "" {
		res.Tag = t
	} else if res.Status == analyze.StatusRelease {
		res.Tag = cfg.Tag(res.Version)
	}
	if p := env[output.KeyPrevious]; p != "" {
		res.Previous = p
	}
	if r := env[output.KeyReason]; r != "" {
		res.Reason = r
	}
	if b := env[output.KeyBump]; b != "" {
		if parsed, err := semver.ParseBump(b); err == nil {
			res.Bump = parsed
		}
	}
	if c := env[output.KeyCommit]; c != "" {
		res.Commit = c
	}
	if fromFile {
		log.Info("handshake loaded", "source", input, "status", string(res.Status), "tag", res.Tag)
	} else {
		log.Info("handshake loaded from the environment", "status", string(res.Status), "tag", res.Tag)
	}
	return res, nil
}

// readHandshake prefers the dotenv file, falls back to the environment (which
// is where GitLab puts a dotenv report in a later job), and returns nothing
// when neither is present.
func readHandshake(path string, log *slog.Logger) (map[string]string, bool) {
	if path != "" {
		if kv, err := output.ReadDotenv(path); err == nil && kv[output.KeyStatus] != "" {
			return kv, true
		} else if err != nil && !os.IsNotExist(err) {
			log.Warn("could not read the handshake file", "path", path, "err", err)
		}
	}
	if os.Getenv(output.KeyStatus) == "" {
		return nil, false
	}
	kv := map[string]string{}
	for _, k := range []string{
		output.KeyStatus, output.KeyVersion, output.KeyTag,
		output.KeyPrevious, output.KeyBump, output.KeyReason, output.KeyCommit,
	} {
		if v := os.Getenv(k); v != "" {
			kv[k] = v
		}
	}
	return kv, false
}
