# Install Commands Manager Runner

Use a Debian or Ubuntu server running systemd on Linux amd64 or arm64. The installer uses curl, OpenSSL and standard system utilities. It installs a prebuilt binary and requires no compiler or container runtime.

Obtain the reviewed installer for a specific release and get the SHA-256 fingerprint of the signing public key through a separately trusted channel. Save and inspect the installer before running it. Replace the example version with the one you verified, and use the HTTPS API origin supplied by the workspace operator.

```sh
sudo sh ./install.sh --version v1.2.3 \
  --key-sha256 "$TRUSTED_KEY_SHA256" --api "$API_ORIGIN"
```

Ask a workspace Owner to register the Runner and issue an enrollment code. Enter it at the hidden terminal prompt. The installer enables and starts the service after enrollment and displays systemd status. Confirm ongoing API connectivity with the workspace Owner by checking that the Runner appears online with a recent last-contact time. If contact does not appear, inspect the service log with `sudo journalctl -u commandsmanager-runner`.

Repeat the same command to recover a partially completed install or start an existing enrollment. Installed files must match the verified release. The service account, identity, approvals and journal are retained.

## Recover a revoked enrollment

If the log reports a rejected Runner credential, ask the workspace Owner to confirm its status. An expired code or lost enrollment response also requires the Owner to revoke the unused registration and issue a replacement code.

For a revoked enrolled identity, stop the unit and reconcile any unknown launches before replacing it. Move the entire state directory into a private root-owned archive and retain it with its job history. Use a fresh registration and rerun the verified installer so it creates fresh state and prompts for the new code.

```sh
sudo systemctl disable --now commandsmanager-runner.service &&
archive=$(sudo mktemp -d /var/lib/commandsmanager-runner.revoked.XXXXXX) &&
sudo mv /var/lib/commandsmanager-runner "$archive/state"
```

Ask the Owner to assign actions to the replacement Runner, then review and approve them locally. Keep the archived identity, approvals and journal together for reconciliation.

## Verify the release independently

Fetch the files from the exact release tag over HTTPS. First compare the fingerprint below with the one received from your trusted source. Then check the signature, read the manifest, and compare the artifact's checksum with the matching architecture line.

```sh
sha256sum release-key.pem
openssl dgst -sha256 -verify release-key.pem -signature release-manifest.sig release-manifest.txt
cat release-manifest.txt
sha256sum commandsmanager-runner-linux-amd64
```

The RSA signature covers the manifest bytes. The manifest contains three ordered lines, `version vN.N.N`, `amd64 <sha256>` and `arm64 <sha256>`. It binds both binaries to that version. A key, fingerprint and installer obtained from the same untrusted download cannot establish trust. The installer itself runs as root before it verifies the artifacts, so its provenance also matters. Signed local assets can be verified and installed with the additional option `--release-dir /path/to/assets`.

## Grant application access

The unit runs as the dedicated `commandsmanager-runner` user. Give that user the minimum read or traversal permissions needed using your normal filesystem permission tools. Keep scripts and application paths outside home directories because the unit uses `ProtectHome=yes`. Its private state is writable. If an action needs a writable application directory, grant the service account access to that directory at the filesystem level and add the exact path to a systemd drop-in with `sudo systemctl edit commandsmanager-runner`.

```ini
[Service]
ReadWritePaths=/srv/myapp/runner-work
```

Create the directory before restarting the service. Test read and write access with a harmless approved action. The service account needs no privileged group membership. See the [security guide](../SECURITY.md) for what an approved script can access.

## Uninstall or replace

Coordinate with the workspace Owner to revoke the Runner before retiring it. Record any unknown job outcomes before discarding local state.

```sh
sudo systemctl disable --now commandsmanager-runner.service
sudo rm /etc/systemd/system/commandsmanager-runner.service \
  /usr/local/bin/commandsmanager-runner /usr/local/bin/cm-runner
sudo systemctl daemon-reload
```

This preserves the service account, state in `/var/lib/commandsmanager-runner`, and any systemd drop-ins. To replace the binary, stop the unit, preserve the same state and service account, remove the installed files as above and run the verified installer for the new version without revoking an identity you intend to retain. Recheck any existing drop-ins before enabling the unit. Follow the [security guide](../SECURITY.md) when backing up preserved state.
