// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

// Command logbox stores log files that users upload for GitHub issues.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/rancher-sandbox/logbox/internal/github"
	"github.com/rancher-sandbox/logbox/internal/server"
	"github.com/rancher-sandbox/logbox/internal/store"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		fmt.Fprintln(os.Stderr, "usage: logbox serve [flags]")
		os.Exit(2)
	}
	if err := serve(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "logbox:", err)
		os.Exit(1)
	}
}

// minCookieKey is in bytes. A key for HMAC-SHA256 should be at least as long as
// the hash.
const minCookieKey = 32

func serve(args []string) error {
	var storeCfg store.Config
	var githubCfg github.Config
	var trustedProxies []netip.Prefix
	flags := flag.NewFlagSet("logbox serve", flag.ExitOnError)
	listen := flags.String("listen", ":8080", "`address` to listen on")
	publicURL := flags.String("public-url", "", "base `URL` for links to uploads (required)")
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
	_ = flags.Parse(args) // exits on error

	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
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
	for _, name := range []string{"github-client-id", "github-private-key-file", "github-client-secret-file", "cookie-key-file"} {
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
	return server.New(server.Config{
		PublicURL:      strings.TrimRight(public.String(), "/"),
		CookieKey:      cookieKey,
		MaxFileSize:    *maxFile << 20,
		MaxTotalSize:   *maxTotal << 30,
		UploadsPerHour: *perHour,
		TrustedProxies: trustedProxies,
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
