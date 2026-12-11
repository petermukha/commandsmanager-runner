# Security

## Trust model

The Runner trusts its service user and local administrator, the configured HTTPS origin, and the host's TLS trust store. It verifies TLS certificates, disables HTTP proxies from the environment, and rejects redirects. The development mode sends credentials only to the fixed loopback API and uses separate state. The API can request an action by ID and revision. Local approval binds that pair to the workspace, script bytes and digest, shell, resolved working directory and timeout. The Runner executes the captured local bytes after checking the approval again under a lock. Changes to the local trust store, approved scripts' dependencies, shell binaries, or the service account can affect what an action does.

Use a dedicated non-root service account. Commands run with that user's privileges outside a security sandbox. The Runner supplies a minimal `PATH` and locale and does not inherit the service environment for child processes. It passes script bytes through a file descriptor and uses the null device for stdin. Actions can still access any files, devices and network resources available to the service account. Unix process-group termination is best effort. A descendant that creates a new group or session can escape group cleanup. systemd control-group termination provides additional containment during service stop.

The separate drafts endpoint delivers assigned script bytes for local review. The review quotes control characters, rechecks the displayed batch before committing and requires an explicit terminal decision. Cloud assignments and reported approval lists provide visibility and do not authorize a local launch. Approved copies and their settings live under the service account. Anyone who controls that account can change its approvals, journal or executable dependencies.

Bootstrap production installs with a reviewed installer and a signing-key fingerprint from an independent trusted source. The installer verifies the signed version manifest and binary checksum before writing installation files. See [installation and verification](docs/INSTALL.md).

## Data sent and stored

Enrollment and Runner credentials appear only in Authorization headers. The Runner sends approved action IDs and revisions, lease identifiers, and job status, exit code and duration. It keeps stdout and stderr separately on the host. Output is bounded to 256 KiB combined per run and rendered as UTF-8, with replacement characters for invalid bytes. Recent output, approval metadata, journal data and the bearer live in a mode `0700` directory with mode `0600` state files. Protect backups the same way. Avoid embedding secrets in scripts or output.

A fresh start permit has a short monotonic deadline. A lost response or durable launch intent cannot be reused. The process launch and cloud acknowledgement are separate operations, so a crash can leave the outcome unknown. A Running report can renew the lease. A stopped service, credential rejection, cancellation request or lost lease triggers best-effort termination. Cancellation from the server takes effect on a successful contact or when the last confirmed lease expires.

## Reporting vulnerabilities

Use the repository's [private vulnerability reporting page](https://github.com/petermukha/commandsmanager-runner/security/advisories/new) when available. If it is unavailable, open an issue asking for a private reporting channel. Keep credentials, private scripts, host details and reproduction data out of public issues.
