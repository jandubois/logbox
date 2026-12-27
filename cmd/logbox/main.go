// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Command logbox stores log files that users upload for GitHub issues, and
// downloads them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/client"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/github"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/retention"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/server"
	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/store"
)

const mainHelp = `Use logbox to download log files that users have uploaded for GitHub issues.
Look in the issue for a link such as https://logs.example.com/<uuid>.

Usage:
  logbox get <link>           download an upload
  logbox login <server URL>   log in with GitHub, once for each server
  logbox serve [flags]        run the server

Run logbox <command> --help for details and examples.
`

const serveHelp = `Use logbox serve to run the server that accepts uploads and lets the members of a
GitHub team download them.

Usage:
  logbox serve [flags]

It stores uploads in an S3 bucket, and deletes them based on the GitHub issues
that mention them. With -dry-run it only logs what it would delete. It doesn't
change anything on GitHub. The credentials for S3 come from the environment or
the AWS configuration files.

Example:
  logbox serve -public-url https://logs.example.com -bucket logs \
    -team-name "Acme support" \
    -github-team acme/log-readers -github-repos acme/app,acme/docs \
    -github-client-id Iv1.8a61f9b3a7aba766 \
    -github-private-key-file key.pem -github-client-secret-file secret \
    -cookie-key-file cookie-key
`

func main() {
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "serve":
		err = serve(os.Args[2:])
	case "login":
		err = login(os.Args[2:])
	case "get":
		err = get(os.Args[2:])
	case "help", "-h", "-help", "--help":
		fmt.Print(mainHelp)
	case "":
		err = usageError("missing command; use get, login or serve, or see logbox --help")
	default:
		err = usageError(fmt.Sprintf("unknown command %q; use get, login or serve, or see logbox --help", command))
	}
	if err != nil {
		// The error can contain text from a server, such as the names in its TLS
		// certificate.
		fmt.Fprintln(os.Stderr, "logbox:", client.Printable(err.Error(), '?'))
		if _, ok := errors.AsType[usageError](err); ok {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// usageError is a mistake on the command line.
type usageError string

func (e usageError) Error() string { return string(e) }

// parseFlags returns the arguments that aren't flags. Flags may also come after
// them. If args ask for help, parseFlags prints the help and exits.
func parseFlags(flags *flag.FlagSet, help string, args []string) ([]string, error) {
	flags.SetOutput(io.Discard) // main prints the error
	var rest []string
	for {
		err := flags.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(help)
			fmt.Print("\nFlags:\n  -h, --help\n    \tprint this help\n")
			flags.SetOutput(os.Stdout)
			flags.PrintDefaults()
			os.Exit(0)
		}
		if err != nil {
			return nil, usageError(fmt.Sprintf("%v; see %s --help", err, flags.Name()))
		}
		if flags.NArg() == 0 {
			return rest, nil
		}
		rest = append(rest, flags.Arg(0))
		args = flags.Args()[1:]
	}
}

// minCookieKey is in bytes. A key for HMAC-SHA256 should be at least as long as
// the hash.
const minCookieKey = 32

// versioningTimeout is for an S3 server that stops answering.
const versioningTimeout = 30 * time.Second

// githubURL replaces GitHub's own addresses in tests. Don't add a flag or an
// environment variable for it to logbox, because a wrong value would send the
// app's credentials to another server.
var githubURL string

func serve(args []string) error {
	var storeCfg store.Config
	githubCfg := github.Config{APIURL: githubURL, LoginURL: githubURL}
	var cleanupCfg retention.Config
	var trustedProxies []netip.Prefix
	flags := flag.NewFlagSet("logbox serve", flag.ContinueOnError)
	listen := flags.String("listen", ":8080", "`address` to listen on")
	publicURL := flags.String("public-url", "", "base `URL` for links to uploads (required)")
	teamName := flags.String("team-name", "", "`name` of the team, as shown on the upload page (required)")
	flags.StringVar(&storeCfg.Bucket, "bucket", "", "S3 bucket `name` (required)")
	flags.StringVar(&storeCfg.Endpoint, "s3-endpoint", "", "`URL` of an S3-compatible server, instead of AWS")
	flags.BoolVar(&storeCfg.PathStyle, "s3-path-style", false, "put the bucket name in the URL path")
	maxFile := flags.Int64("max-file-mib", 500, "largest file to accept, in `MiB`")
	maxTotal := flags.Int64("max-total-gib", 100, "largest total size of all uploads, in `GiB`")
	perHour := flags.Int("uploads-per-hour", 20, "uploads to accept per hour from each client address")
	flags.Func("trusted-proxies", "comma-separated `CIDRs` of the proxies whose X-Forwarded-For header counts",
		func(value string) error {
			for cidr := range strings.SplitSeq(value, ",") {
				prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
				if err != nil {
					return err
				}
				trustedProxies = append(trustedProxies, prefix)
			}
			return nil
		})
	team := flags.String("github-team", "", "`org/team-slug` of the team that may download (required)")
	flags.StringVar(&githubCfg.ClientID, "github-client-id", "", "client `ID` of the GitHub App (required)")
	privateKeyFile := flags.String("github-private-key-file", "", "`file` with the GitHub App's private key (required)")
	clientSecretFile := flags.String("github-client-secret-file", "", "`file` with the GitHub App's client secret (required)")
	cookieKeyFile := flags.String("cookie-key-file", "", "`file` with at least 32 random bytes for signing cookies (required)")
	repos := flags.String("github-repos", "", "comma-separated `owner/repo` list whose issues decide when to delete uploads (required)")
	flags.StringVar(&cleanupCfg.PruneLabel, "prune-label", "logbox/prune", "`name` of the issue label that requests the deletion of all uploads mentioned in the issue, except those that an issue without the label also mentions")
	flags.StringVar(&cleanupCfg.KeepLabel, "keep-label", "logbox/keep", "`name` of the issue label that prevents the deletion of all uploads mentioned in the issue, even after the issue is closed; it wins over -prune-label")
	flags.DurationVar(&cleanupCfg.ClosedLimit, "keep-closed", 90*24*time.Hour, "`time` to keep an upload after all issues that mention it are closed, but at least as long as -keep-unreferenced")
	flags.DurationVar(&cleanupCfg.UnreferencedLimit, "keep-unreferenced", 7*24*time.Hour, "`time` to keep an upload that isn't mentioned in any issue")
	flags.DurationVar(&cleanupCfg.Interval, "cleanup-interval", 15*time.Minute, "`time` between cleanup passes")
	flags.BoolVar(&cleanupCfg.DryRun, "dry-run", false, "log what the cleanup would delete, but don't delete it")
	rest, err := parseFlags(flags, serveHelp, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError(fmt.Sprintf("unexpected argument %q; see logbox serve --help", rest[0]))
	}
	if storeCfg.Bucket == "" {
		return errors.New("-bucket is required")
	}
	public, err := url.Parse(*publicURL)
	if err != nil || public.Host == "" || (public.Scheme != "http" && public.Scheme != "https") {
		return errors.New("-public-url must be an http or https URL")
	}
	if *maxFile <= 0 || *maxTotal <= 0 || *perHour <= 0 {
		return errors.New("-max-file-mib, -max-total-gib and -uploads-per-hour must be greater than zero")
	}
	org, slug, _ := strings.Cut(*team, "/")
	if org == "" || slug == "" || strings.Contains(slug, "/") {
		return errors.New("-github-team must have the form org/team-slug")
	}
	githubCfg.Org, githubCfg.Team = org, slug
	if cleanupCfg.Repos, err = parseRepos(*repos); err != nil {
		return err
	}
	if cleanupCfg.PruneLabel == "" || cleanupCfg.KeepLabel == "" {
		return errors.New("-prune-label and -keep-label must not be empty")
	}
	if strings.EqualFold(cleanupCfg.PruneLabel, cleanupCfg.KeepLabel) {
		return errors.New("-prune-label and -keep-label must be different; capital letters don't make a difference")
	}
	if cleanupCfg.ClosedLimit <= 0 || cleanupCfg.UnreferencedLimit <= 0 || cleanupCfg.Interval <= 0 {
		return errors.New("-keep-closed, -keep-unreferenced and -cleanup-interval must be greater than zero")
	}
	for _, name := range []string{"team-name", "github-client-id", "github-private-key-file", "github-client-secret-file", "cookie-key-file"} {
		if flags.Lookup(name).Value.String() == "" {
			return fmt.Errorf("-%s is required", name)
		}
	}
	cookieKey, err := readSecrets(&githubCfg, *privateKeyFile, *clientSecretFile, *cookieKeyFile)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// The SDK writes some errors to the standard logger.
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// A second signal ends the process at once.
	context.AfterFunc(ctx, stop)

	st, err := store.New(ctx, storeCfg)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log.Info("listening", "address", listener.Addr().String())
	gh := github.New(githubCfg)
	// Uploads have to work even if GitHub is down, so don't wait for it.
	go checkTeam(ctx, gh, *team, log)
	go checkLabels(ctx, gh, cleanupCfg, log)
	go checkVersioning(ctx, st, log)
	var cleanup sync.WaitGroup
	cleanup.Go(func() { retention.New(cleanupCfg, st, gh, log).Run(ctx) })
	defer cleanup.Wait()
	defer stop() // ends the cleanup if the server fails
	return server.New(server.Config{
		PublicURL:        strings.TrimRight(public.String(), "/"),
		TeamName:         *teamName,
		CookieKey:        cookieKey,
		MaxFileSize:      *maxFile << 20,
		MaxTotalSize:     *maxTotal << 30,
		UploadsPerHour:   *perHour,
		TrustedProxies:   trustedProxies,
		KeepClosed:       cleanupCfg.ClosedLimit,
		KeepUnreferenced: cleanupCfg.UnreferencedLimit,
	}, st, gh, log).Serve(ctx, listener)
}

// checkTeam logs whether logbox can read the GitHub team. Otherwise a wrong team
// name would only show when members can't download. It doesn't check the client
// secret.
func checkTeam(ctx context.Context, gh *github.Client, team string, log *slog.Logger) {
	if err := gh.CheckTeam(ctx); err != nil {
		log.Error("can't read the GitHub team, and downloads fail until this is fixed", "team", team, "error", err)
		return
	}
	log.Info("found the GitHub team", "team", team)
}

// checkLabels logs an error for each label that a repo doesn't have. Otherwise
// nobody would notice that a typo makes logbox ignore the label on all issues.
func checkLabels(ctx context.Context, gh *github.Client, cfg retention.Config, log *slog.Logger) {
	for _, repo := range cfg.Repos {
		for _, label := range []struct{ name, missing string }{
			{cfg.PruneLabel, "can't find the prune label, so logbox ignores requests for deletion in this repo until the label exists and the GitHub App can read the repo"},
			{cfg.KeepLabel, "can't find the keep label, so nobody can use it to protect uploads in this repo until the label exists and the GitHub App can read the repo"},
		} {
			log := log.With("repo", repo, "label", label.name)
			if ok, err := gh.HasLabel(ctx, repo, label.name); err != nil {
				log.Error("can't check whether the repo has the label", "error", err)
			} else if !ok {
				log.Error(label.missing)
			}
		}
	}
}

// checkVersioning logs a warning if S3 may keep copies of deleted uploads.
func checkVersioning(ctx context.Context, st *store.Store, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, versioningTimeout)
	defer cancel()
	if keeps, err := st.KeepsOldVersions(ctx); err != nil {
		log.Error("can't check whether the bucket has versioning", "error", err)
	} else if keeps {
		log.Warn("the bucket has or had versioning, so S3 may keep copies of deleted uploads unless a lifecycle rule expires old versions")
	}
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

func parseRepos(value string) ([]string, error) {
	var repos []string
	for repo := range strings.SplitSeq(value, ",") {
		repo = strings.TrimSpace(repo)
		if !repoPattern.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
			return nil, errors.New("-github-repos must be a comma-separated list of repos in the form owner/repo")
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

// readSecrets adds the app's secrets to cfg and returns the cookie key. Its
// errors don't contain any part of a secret.
func readSecrets(cfg *github.Config, privateKeyFile, clientSecretFile, cookieKeyFile string) ([]byte, error) {
	data, err := os.ReadFile(privateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("-github-private-key-file: %w", err)
	}
	if cfg.PrivateKey, err = github.ParsePrivateKey(data); err != nil {
		return nil, fmt.Errorf("-github-private-key-file: %w", err)
	}
	if data, err = os.ReadFile(clientSecretFile); err != nil {
		return nil, fmt.Errorf("-github-client-secret-file: %w", err)
	}
	if cfg.ClientSecret = strings.TrimRight(string(data), "\r\n"); cfg.ClientSecret == "" {
		return nil, errors.New("-github-client-secret-file: file is empty")
	}
	cookieKey, err := os.ReadFile(cookieKeyFile)
	if err != nil {
		return nil, fmt.Errorf("-cookie-key-file: %w", err)
	}
	if len(cookieKey) < minCookieKey {
		return nil, fmt.Errorf("-cookie-key-file: key has fewer than %d bytes", minCookieKey)
	}
	return cookieKey, nil
}
