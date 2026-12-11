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

## Enrollment and service

Create a dedicated, unprivileged user and give it a private state directory with mode `0700`. Use a local filesystem that supports atomic rename, fsync, and file locks. Install the binary where this user can execute it. A workspace Owner issues an enrollment credential. As the service user, pass it through a protected file or pipe on standard input.

```sh
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner enroll \
  --api https://api.example.com < /path/to/private/enrollment
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner status
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner run
```

Use the origin supplied by the workspace operator. Remove the enrollment file after use. An expired or lost enrollment response requires the Owner to revoke the old identity and issue a new credential. Enroll the replacement into a fresh state directory and preserve the old journal for reconciliation. The local development flag `--dev` uses only `http://127.0.0.1:8081` and requires separate enrollment and state.

For systemd, review [the unit example](packaging/commandsmanager-runner.service), set the binary and state paths for your installation, and install it as a system unit. Provision and enroll the private directory before starting the unit. Use `systemctl daemon-reload` and `systemctl enable --now commandsmanager-runner` after installing the unit. Keep approved scripts in a location the service can read, such as a directory under `/srv`. Add writable application paths explicitly if an approved action needs them. Run `systemctl stop commandsmanager-runner` for a controlled shutdown.

## Local approvals

Obtain the workspace action ID and exact revision from the workspace operator. Review the local script and its dependencies as the administrator before approving it. The approval records the script's SHA-256 digest, shell, resolved working directory and timeout.

```sh
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner actions approve \
  --action "$ACTION_ID" --revision "$REVISION" --script /srv/actions/check.sh \
  --shell sh --directory /srv/actions --timeout 30
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner actions list
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner actions revoke --action "$ACTION_ID"
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner history
```

Supported shells are `/bin/sh` and `/bin/bash` when installed. Use local UTF-8 scripts of at most 32 KiB. Changes to script bytes or settings require review and explicit reapproval. Revocation prevents a future launch. Use job cancellation or stop the service to end a running action. If an approval report includes a server revision that is no longer available, the Runner clears the server's reported list. Reconcile the stale local entries to restore discovery. The Runner never substitutes a newer revision.

## Job recovery

The Runner stores its poll lease before requesting delivery. It records that authorization is in progress before asking for a start permit, then records an irreversible launch intent before spawning a process. A lost authorization response cannot be retried as permission. A journal entry describing an uncertain launch prevents later launches until an operator verifies that the old process and its descendants are gone.

After checking the host and the server's job history, stop the service and acknowledge the uncertainty locally:

```sh
commandsmanager-runner --state-dir /var/lib/commandsmanager-runner reconcile --job "$JOB_ID"
```

Reconciliation records an unknown outcome and preserves the local veto against rerunning that job. Job history retains the most recent 20 results and their bounded local output. Preserve the journal and its job vetoes for the life of the identity. A crash can leave an unknown outcome between process launch and acknowledgement.
