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

func serve(args []string) error {
	var storeCfg store.Config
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
	return server.New(server.Config{
		PublicURL:      strings.TrimRight(*publicURL, "/"),
		MaxFileSize:    *maxFile << 20,
		MaxTotalSize:   *maxTotal << 30,
		UploadsPerHour: *perHour,
		TrustedProxies: trustedProxies,
	}, st, log).Serve(ctx, listener)
}
