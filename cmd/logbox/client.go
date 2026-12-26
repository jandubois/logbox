// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rancher-sandbox/rancher-desktop-logbox/internal/client"
)

const loginHelp = `Use logbox login once for each logbox server, before the first logbox get, and
again when logbox get asks for it. It needs a person who can open a browser and
enter a code, so a script can't run it.

Usage:
  logbox login <server URL>

Arguments:
  <server URL>
    	start of the links to uploads, such as https://logs.example.com

Log in only to a server that you trust, because it receives your GitHub token.
Don't log in to a server only because a link in an issue leads to it.

The command stores the login in the OS keychain, where it replaces an earlier
login for the same server. It doesn't write the login to a file.

Example:
  logbox login https://logs.example.com
`

const getHelp = `Use logbox get to download a log file when a GitHub issue has a link to a logbox
server, such as https://logs.example.com/<uuid>. Only members of the server's
GitHub team can download, and they have to run logbox login first.

Usage:
  logbox get [--output <path>] <link>
  logbox get [--output <path>] --server <URL> <uuid>

Arguments:
  <link>
    	link to the upload, in the form https://<host>/<uuid>
  <uuid>
    	last part of the link, if --server has the rest

The command saves the file as <uuid>-<filename> in the current directory and
prints its path. All other messages go to stderr. It checks the SHA-256 checksum,
never overwrites a file, and doesn't extract archives. The file comes from an
anonymous user, so don't trust its content. The command may also renew the login
in the OS keychain. It doesn't change anything on the server.

With --output - the data goes to stdout before the checksum is checked. If the
command fails, don't use that data.

Examples:
  logbox get https://logs.example.com/0b6e0c4e-6f0c-4b7e-9d53-5c2f3f0e8a11
  logbox get --output - https://logs.example.com/0b6e0c4e-6f0c-4b7e-9d53-5c2f3f0e8a11 >logs.tar.gz
`

func login(args []string) error {
	flags := flag.NewFlagSet("logbox login", flag.ContinueOnError)
	rest, err := parseFlags(flags, loginHelp, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageError("logbox login needs one argument, the server URL; see logbox login --help")
	}
	return untilSignal(func(ctx context.Context) error {
		return client.New(os.Stdout, os.Stderr).Login(ctx, rest[0])
	})
}

func get(args []string) error {
	flags := flag.NewFlagSet("logbox get", flag.ContinueOnError)
	output := flags.String("output", "", "`path` for the file, or - for stdout, instead of <uuid>-<filename>")
	server := flags.String("server", "", "`URL` of the server, if the argument is only a UUID")
	rest, err := parseFlags(flags, getHelp, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageError("logbox get needs one argument, the link to an upload; see logbox get --help")
	}
	link := rest[0]
	if *server != "" {
		link = strings.TrimRight(*server, "/") + "/" + link
	}
	return untilSignal(func(ctx context.Context) error {
		return client.New(os.Stdout, os.Stderr).Get(ctx, link, *output)
	})
}

// untilSignal calls run, and cancels the context after a signal, so that run can
// clean up. The process then ends as if it hadn't caught the signal. Otherwise a
// shell script would continue with its next command after Ctrl+C.
func untilSignal(run func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		// nohup and some shells start a background job with signals ignored.
		// Notify would turn those signals on again.
		if !signal.Ignored(sig) {
			signal.Notify(signals, sig)
		}
	}
	received := make(chan os.Signal, 1)
	go func() {
		sig := <-signals
		signal.Reset() // a second signal ends the process at once
		received <- sig
		cancel()
	}()

	err := run(ctx)
	select {
	case sig := <-received:
		if self, findErr := os.FindProcess(os.Getpid()); findErr == nil && self.Signal(sig) == nil {
			time.Sleep(time.Second) // the signal ends the process before that
		}
		// Windows can't send these signals.
		return errors.New("interrupted")
	default:
		return err
	}
}
