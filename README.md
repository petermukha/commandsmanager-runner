# Commands Manager Runner

Commands Manager Runner is a Linux service for executing parameterless, locally approved actions. It polls the Commands Manager API over outbound HTTPS. The server sends an action ID and revision. The Runner executes the corresponding local script after checking its approval and obtaining a live start permit.

## Build and test

Use Go 1.26 or newer. The Runner has no external Go module dependencies.

```sh
go build -o commandsmanager-runner ./cmd/commandsmanager-runner
go test -race ./...
go vet ./...
go mod verify
```

The Unix `execution` package can be used independently of the service and its authorization logic. It inherits the caller environment when none is provided and removes Unix shell startup file variables. See [SECURITY.md](SECURITY.md) for the trust model.

## Install and review

Follow the [installation guide](docs/INSTALL.md) to install a pinned release, enroll and start the systemd service. A workspace Owner can assign up to 16 exact action revisions per Runner. Review them in a terminal.

```sh
sudo cm-runner actions review
sudo cm-runner actions list
sudo cm-runner history
```

Review displays quoted script lines, the revision, effective user, shell, resolved working directory and timeout. Enter a comma-separated selection or type `all` for the displayed batch. Enter with no input cancels. Defaults are `/bin/sh`, a private working directory under the state directory and 30 seconds. Set `--shell`, `--directory` or `--timeout` on the review command to change those defaults. The approved copies are local and content-addressed. A changed or removed assignment blocks future cloud jobs. A new revision needs its own review.

For repeatable settings, pass `--import /absolute/path/actions.yaml` to the same review command. Use this restricted YAML format with a service-readable file and absolute paths. Replace the example action ID and revision with the assigned values. Each script file must match the corresponding assigned draft byte for byte.

```yaml
actions:
  - action: "0123456789abcdef0123456789abcdef"
    revision: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    script: /srv/actions/check.sh
    shell: sh
    directory: /srv/actions
    timeout: 30
```

Each entry needs all six fields. The parser accepts simple plain values and double-quoted strings. It rejects aliases, tags, directives, multiline values and unknown fields. Imported entries still require an explicit terminal decision.

## Manual local approvals

Obtain the workspace action ID and exact revision from the workspace operator. Review the local script and its dependencies as the administrator before approving it. The approval records the script's SHA-256 digest, shell, resolved working directory and timeout.

```sh
sudo cm-runner actions approve \
  --action "$ACTION_ID" --revision "$REVISION" --script /srv/actions/check.sh \
  --shell sh --directory /srv/actions --timeout 30
sudo cm-runner actions list
sudo cm-runner actions revoke --action "$ACTION_ID"
sudo cm-runner history
```

Supported shells are `/bin/sh` and `/bin/bash` when installed. Use local UTF-8 scripts of at most 32 KiB. Changes to script bytes, settings or revision require explicit reapproval. Revocation prevents a future launch. Use job cancellation or stop the service to end a running action.

The Runner reports current assignments that match an exact local approval and still pass local script and settings checks. It refreshes the report about once a minute while idle and connected. Removed or stale assignments drop out of the report without affecting unrelated approvals, local copies or job history.

## Job recovery

The Runner stores its poll lease before requesting delivery. It records that authorization is in progress before asking for a start permit, then records an irreversible launch intent before spawning a process. A lost authorization response cannot be retried as permission. A journal entry describing an uncertain launch prevents later launches until an operator verifies that the old process and its descendants are gone.

After checking the host and the server's job history, stop the service and acknowledge the uncertainty locally:

```sh
sudo cm-runner reconcile --job "$JOB_ID"
```

Reconciliation records an unknown outcome and preserves the local veto against rerunning that job. Job history retains the most recent 20 results and their bounded local output. Preserve the journal and its job vetoes for the life of the identity. A crash can leave an unknown outcome between process launch and acknowledgement.
