# Logbox

Logs can contain passwords and details about internal networks, but anyone can
download a file that is attached to a public GitHub issue. With logbox, users
upload the file to a server instead and put a link to it in their issue. Only
members of one GitHub team can download the file. Logbox deletes it some time
after the issue is closed, unless a label on the issue tells it to keep the file.

## Upload a file

Open the address of the server in a browser and choose a file. You don't need to
log in. Then paste the link into your GitHub issue.

You can also upload with curl, which prints the link:

```sh
curl --upload-file logs.zip https://logs.example.com/
```

## Download a file

Open the link in a browser and log in with GitHub. Members of the team then get
the file.

On the command line, install logbox with Go and log in once for each server.
After that, `logbox get` downloads the file and verifies its checksum:

```sh
go install github.com/rancher-sandbox/rancher-desktop-logbox/cmd/logbox@latest
logbox login https://logs.example.com
logbox get https://logs.example.com/0b6e0c4e-6f0c-4b7e-9d53-5c2f3f0e8a11
```

This `go install` command fails until the repo has moved to `rancher-sandbox`.
Until then, clone the repo and run `make install` in it. That installs logbox in
`/usr/local/bin`. If you can't write to that directory, choose another one, as in
`make install BINDIR=~/.local/bin`.

Add `--help` to a command for details.

The files come from anonymous users, so don't trust what is in them.

## When logbox deletes a file

Every 15 minutes, logbox reads the GitHub issues of the configured repos and
applies the first rule that matches:

| The file is mentioned in | Logbox deletes it |
|---|---|
| at least one issue with the label `logbox/keep` | not while the issue has the label |
| only issues with the label `logbox/prune` | within about 30 minutes |
| an open issue | not yet |
| closed issues only | 90 days after the last of them was closed, but at the earliest 7 days after the upload |
| no issue | 7 days after the upload |

These are the default times and labels. The server's operator can change them.

- Pull requests count as issues. A mention counts in the description and in the
  comments, but not in a code review.
- To keep a file for longer, add `logbox/keep` to an issue that mentions it. The
  file then stays even if the issue was closed long ago. This label always wins
  over `logbox/prune`, whether both are on the same issue or on different ones.
- A kept file stays until somebody removes the label, or the link to the file,
  from the issue. After that, the other rules apply again. So if the issue was
  closed long ago, logbox deletes the file within about 30 minutes.
- Kept files count towards the limit for the total size of all files. When the
  files reach that limit, logbox refuses new uploads. So remove the label when you
  no longer need the file.
- If only some of the issues that mention the file have the label `logbox/prune`,
  logbox ignores the issues with the label and applies the other rules to the
  rest. For example, the file stays while an issue without the label is open, no
  matter who put the link there. To have the file deleted, add the label to that
  issue too, or remove the link from it.
- If a file stays even though an issue that mentions it has the label
  `logbox/prune`, the log of the server has a warning. Its `blocking_issue` is an
  issue that prevents the deletion, and `keep_label` is true if that issue has the
  label `logbox/keep`.
- Both labels also apply to files that somebody adds to the issue later. If the
  issue has the label `logbox/prune`, open a new issue to send logs again.
- After the deletion, the link tells team members when and why logbox deleted the
  file.

## Set up a server

You need:

- a Kubernetes cluster with an Ingress controller
- Helm and kubectl
- a namespace in the cluster, called `logbox` in the examples below
- a DNS name that points to the Ingress controller, and a TLS certificate for it
- a private S3 bucket
- outgoing connections from the cluster to S3, `github.com` and `api.github.com`
- a GitHub App, which an owner of the GitHub organization has to create or
  approve

The comments in [`values.yaml`](chart/logbox/values.yaml) describe all settings.

### S3 bucket

Use a new bucket and leave versioning off. With versioning, S3 keeps a copy of
each deleted file, and turning it off later doesn't remove the old copies. If you
can't avoid versioning, add a lifecycle rule that soon expires old versions.
Backups and replication of the bucket keep copies too.

If you move to another bucket later, stop logbox before you copy the files, and
start it again only when the copy is complete. Logbox stores each upload as two
objects. If it finds only one of them in the new bucket, it assumes that the
upload is incomplete or partly deleted, and removes the rest.

Logbox needs these permissions:

| Resource | Actions |
|---|---|
| the bucket | `s3:ListBucket`, `s3:ListBucketMultipartUploads`, `s3:GetBucketVersioning` |
| `uploads/*` in the bucket | `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject`, `s3:AbortMultipartUpload` |
| `deleted/*` in the bucket | `s3:GetObject`, `s3:PutObject` |

Don't restrict `s3:ListBucket` to a prefix. S3 would then answer with status 403
instead of 404 when a file doesn't exist. Then logbox couldn't finish a
deletion, and all later cleanups would fail too.

Logbox can get these permissions from an IAM role or from an access key. The
comments on `serviceAccount` and `s3.secretName` in `values.yaml` describe both.

### GitHub App

1. Create a GitHub App in the organization of the team. `values.yaml` lists its
   settings under `github`.
2. Install the app in the organization, and give it access to the repos whose
   issues logbox should read.
3. Create a client secret and a private key for the app. Store both in a
   Kubernetes secret, together with a random key for cookies. The comment on
   `github.secretName` in `values.yaml` has the commands.
4. Create the labels `logbox/prune` and `logbox/keep` in each of the repos.

Logbox only reads from GitHub. It doesn't change issues or labels.

### Install the chart

Write your settings to a file such as `my-values.yaml`. Set everything in the
first section of `values.yaml`, "Required settings", except what is marked as
optional. Also look at these settings:

- **`ingress.tlsSecretName`:** the name of the Kubernetes secret with your TLS
  certificate.
- **`trustedProxies`:** without it, all users share the limits for uploads and
  failed logins, so one stranger can lock everyone out.
- **`ingress.annotations`:** most Ingress controllers refuse large uploads or cut
  off slow ones until you change their settings. The comment describes how.
- **`retention.dryRun`:** set it to `true` for the first days. Logbox then only
  logs what it would delete. The upload page doesn't mention this, and still
  tells users when logbox deletes their files. So remember to set it back to
  `false` afterwards.

We will publish the image only after the repo has moved to `rancher-sandbox`.
Until then, build it in a clone of this repo, for the platform of your cluster's
nodes. Push it to a registry from which they can pull without a Kubernetes pull
secret, and set `image` in your file to the same name:

```sh
docker build --platform linux/amd64 --tag registry.example.com/logbox:0.1.0 .
docker push registry.example.com/logbox:0.1.0
```

Then run this command in the clone:

```sh
helm install logbox chart/logbox --namespace logbox --values my-values.yaml
```

Helm then prints what to look for in the log of the server.

## Run the server

### Give people access

To let people download files, add them to the GitHub team. Those who aren't in the
team's organization yet, such as people from another organization, have to join it
too. So an owner of the team's organization has to add them, and GitHub sends them
an invitation. They can download files as soon as they accept it.

Logbox checks the team before each download, so when you remove somebody from the
team, they lose access at once.

### Watch the log

Logbox writes one line in JSON for each upload, download and deletion. The line
for a download has the user's GitHub login, even if logbox refused the download
because the user isn't in the team. Kubernetes deletes the log together with the
Pod, so collect it somewhere else if you want to know later who downloaded a file.

A line with the level `ERROR` can be harmless, for example when GitHub was down
for a moment. But look into these messages if they keep coming back:

| Message | What to do |
|---|---|
| `can't read the issues, so this pass doesn't delete any complete uploads` | Check the names in `github.repos`, and whether the GitHub App can read these repos. |
| `can't list the uploads` or `can't delete upload` | Check the bucket and the permissions for it. |
| `upload refused, because the storage is full` | Raise `limits.maxTotalGiB`, shorten `retention.keepClosed` or `retention.keepUnreferenced`, or remove the label `logbox/keep` from issues whose files you no longer need. |
| `login failed` | Check the client secret of the GitHub App. |

`https://logs.example.com/healthz` answers `ok` as long as the server runs. It
doesn't check S3 or GitHub.

### Change a setting or update logbox

To change a setting, edit your file and run the Helm command again with `upgrade`
instead of `install`.

To update logbox, check out the new version of this repo and run the same command.
The chart contains the name of the published image, but `image` in your file
overrides it. So if you build the image yourself, first push the new one with a
new tag, and change the tag in your file.

Both usually restart logbox. The old Pod stops before the new one starts, so for a
short time users can't upload or download. Logbox gives running transfers 20
seconds to finish, and then cuts them off.

### Replace a key

1. Create the new key, but don't delete the old one yet.
2. Delete the Kubernetes secret and create it again. You need the files for all of
   its keys, also for those that didn't change. The comments on
   `github.secretName` and `s3.secretName` in `values.yaml` describe how.
3. Restart logbox with
   `kubectl rollout restart deployment/logbox --namespace logbox`.
4. Download a file in a private browser window, so that you have to log in again.
   If that works, delete the old key.

If you replace `cookie-key`, everyone has to log in again in the browser.

### Uninstall logbox

Run `helm uninstall logbox --namespace logbox`. This doesn't delete the Kubernetes
secrets, the bucket or the files in it. Delete them yourself, because without
logbox the files stay forever.

## Development

You need Go and Helm. The tests use
[versitygw](https://github.com/versity/versitygw) as their S3 server, so install
it once:

```sh
make versitygw
make test lint lint-chart
```

To try logbox in Rancher Desktop:

1. Select the container engine dockerd (moby), turn on Kubernetes, and run
   `make image`.
2. Run `kubectl create namespace logbox`. Then follow the steps under
   [GitHub App](#github-app) to create an app for testing. Its callback URL is
   `http://localhost/auth/callback`.
3. Raise the timeout of Traefik's entry point `web`, or it cuts off uploads after
   60 seconds. The comment on `ingress.annotations` in `values.yaml` describes
   how.
4. Put the team, the client ID and the repos of your app into `my-values.yaml`,
   and install the chart with the settings for testing:

   ```sh
   helm install logbox chart/logbox --namespace logbox \
     --values chart/logbox/values-rancher-desktop.yaml --values my-values.yaml
   ```

With these settings, logbox deletes files after a few minutes. The chart also
starts a small S3 server in the cluster. Uninstalling the chart deletes that
server with all its files.

## License

Logbox is licensed under the [Apache License 2.0](LICENSE).
