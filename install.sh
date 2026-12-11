#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set +x
set -eu
umask 077
export LC_ALL=C

die() { printf '%s\n' "Installation stopped: $*" >&2; exit 1; }
progress() { printf '%s\n' "$*"; }

version=
pin=
origin=
release_dir=
dev=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --version|--key-sha256|--api|--release-dir)
            [ "$#" -ge 2 ] || die "missing value for $1"
            case "$1" in
                --version) version=$2 ;;
                --key-sha256) pin=$2 ;;
                --api) origin=$2 ;;
                --release-dir) release_dir=$2 ;;
            esac
            shift 2 ;;
        --dev) dev=1; shift ;;
        *) die "unknown install option" ;;
    esac
done
printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || die "use an explicit release version such as v1.2.3"
printf '%s\n' "$pin" | grep -Eq '^[0-9a-f]{64}$' || die "provide the independently verified release key SHA-256"
if [ -n "$dev" ]; then
    [ -n "$release_dir" ] && [ -z "$origin" ] || die "development mode requires local release fixtures and uses the fixed loopback API"
else
    case "$origin" in https://?*) ;; *) die "provide the HTTPS API origin" ;; esac
fi

[ "$(id -u)" -eq 0 ] || die "run the installer as root"
[ -r /etc/os-release ] || die "could not identify this system"
# This file is supplied by the operating system.
. /etc/os-release
case "${ID:-}" in ubuntu|debian) ;; *) die "this installer supports Ubuntu and Debian" ;; esac
case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) die "this architecture is unsupported" ;; esac
[ "$(uname -s)" = Linux ] && [ "$(cat /proc/1/comm)" = systemd ] || die "Linux with systemd as PID 1 is required"
for command in openssl sha256sum runuser useradd install systemctl stty flock getent awk; do
    command -v "$command" >/dev/null 2>&1 || die "$command is required. Install it through your normal OS administration process."
done
if [ -z "$release_dir" ]; then
    command -v curl >/dev/null 2>&1 || die "curl is required for downloading the release"
fi
exec 8>/run/lock/commandsmanager-runner-install.lock
flock -n 8 || die "another installation is in progress"

work=$(mktemp -d)
tty_state=
cleanup() {
    if [ -n "$tty_state" ]; then stty "$tty_state" </dev/tty 2>/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

progress "Verifying release $version for Linux $arch..."
fetch() {
    name=$1
    maximum=$2
    if [ -n "$release_dir" ]; then
        [ -f "$release_dir/$name" ] || die "release fixture $name is missing"
        head -c "$((maximum + 1))" -- "$release_dir/$name" >"$work/$name" || die "could not read release file $name"
    else
        curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
            --connect-timeout 10 --max-time 120 --max-filesize "$maximum" \
            --output "$work/$name" "https://github.com/petermukha/commandsmanager-runner/releases/download/$version/$name" ||
            die "could not download $name"
    fi
    [ "$(wc -c <"$work/$name")" -le "$maximum" ] || die "$name exceeds its allowed size"
}
artifact=commandsmanager-runner-linux-$arch
fetch release-key.pem 16384
fetch release-manifest.txt 16384
fetch release-manifest.sig 16384
[ "$(sha256sum "$work/release-key.pem" | cut -d ' ' -f 1)" = "$pin" ] || die "the release key does not match the trusted fingerprint"
modulus=$(openssl rsa -pubin -in "$work/release-key.pem" -noout -modulus 2>/dev/null) ||
    die "the release key must be RSA"
modulus=${modulus#Modulus=}
[ "$(wc -c <"$work/release-manifest.sig")" -eq "$(((${#modulus} + 1) / 2))" ] ||
    die "the release metadata signature is invalid"
openssl dgst -sha256 -verify "$work/release-key.pem" -signature "$work/release-manifest.sig" \
    "$work/release-manifest.txt" >/dev/null 2>&1 || die "the release metadata signature is invalid"
checksum=$(awk -v expected="$version" -v architecture="$arch" '
    NR == 1 { if ($0 != "version " expected) exit 1 }
    NR == 2 { if (NF != 2 || $1 != "amd64" || length($2) != 64 || $2 !~ /^[0-9a-f]+$/) exit 1 }
    NR == 3 { if (NF != 2 || $1 != "arm64" || length($2) != 64 || $2 !~ /^[0-9a-f]+$/) exit 1 }
    NR == 2 || NR == 3 { if ($1 == architecture) checksum = $2 }
    END { if (NR != 3 || checksum == "") exit 1; print checksum }
' "$work/release-manifest.txt") || die "the signed metadata does not match the pinned release"
fetch "$artifact" 33554432
[ "$(sha256sum "$work/$artifact" | cut -d ' ' -f 1)" = "$checksum" ] || die "the binary checksum does not match the signed release"

account=commandsmanager-runner
state=/var/lib/commandsmanager-runner
binary=/usr/local/bin/commandsmanager-runner
shortcut=/usr/local/bin/cm-runner
unit=/etc/systemd/system/commandsmanager-runner.service

cat >"$work/unit" <<'UNIT'
[Unit]
Description=Commands Manager Runner
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
User=commandsmanager-runner
Group=commandsmanager-runner
StateDirectory=commandsmanager-runner
StateDirectoryMode=0700
UMask=0077
ExecStart=/usr/local/bin/commandsmanager-runner --state-dir /var/lib/commandsmanager-runner run
Restart=on-failure
RestartSec=10s
RestartPreventExitStatus=2
TimeoutStopSec=15s
KillMode=control-group
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes

[Install]
WantedBy=multi-user.target
UNIT
if [ -n "$dev" ]; then
    sed -i 's|^ExecStart=/usr/local/bin/commandsmanager-runner |&--dev |' "$work/unit"
fi
cat >"$work/shortcut" <<'SHORTCUT'
#!/bin/sh
set -eu
if [ "$(id -u)" -eq 0 ]; then
    exec /usr/sbin/runuser -u commandsmanager-runner -- /usr/local/bin/commandsmanager-runner "$@"
fi
exec /usr/local/bin/commandsmanager-runner "$@"
SHORTCUT

check_installed() {
    mode=$1
    proposed=$2
    installed=$3
    if [ -e "$installed" ] || [ -L "$installed" ]; then
        [ ! -L "$installed" ] && [ -f "$installed" ] &&
            [ "$(stat -c '%u:%g:%a' "$installed")" = "0:0:$mode" ] && cmp -s "$proposed" "$installed" ||
            die "existing $installed differs. Follow the documented manual replacement procedure."
    fi
}
check_installed 755 "$work/$artifact" "$binary"
check_installed 755 "$work/shortcut" "$shortcut"
check_installed 644 "$work/unit" "$unit"

progress "Preparing the dedicated service account and private state..."
if ! getent passwd "$account" >/dev/null; then
    useradd --system --user-group --home-dir "$state" --no-create-home --shell /usr/sbin/nologin "$account"
fi
entry=$(getent passwd "$account")
[ "$(id -u "$account")" -gt 0 ] && [ "$(id -gn "$account")" = "$account" ] &&
    [ "$(id -G "$account")" = "$(id -g "$account")" ] &&
    [ "$(printf '%s\n' "$entry" | cut -d : -f 6-7)" = "$state:/usr/sbin/nologin" ] ||
    die "the existing service account is not dedicated to the Runner"
if [ ! -e "$state" ] && [ ! -L "$state" ]; then
    install -d -o "$account" -g "$account" -m 0700 "$state"
fi
[ ! -L "$state" ] && [ -d "$state" ] && [ "$(stat -c '%u:%g:%a' "$state")" = "$(id -u "$account"):$(id -g "$account"):700" ] ||
    die "existing state has unexpected ownership or mode"
[ -f "$binary" ] || install -o root -g root -m 0755 "$work/$artifact" "$binary"
[ -f "$shortcut" ] || install -o root -g root -m 0755 "$work/shortcut" "$shortcut"
[ -f "$unit" ] || install -o root -g root -m 0644 "$work/unit" "$unit"

if [ -e "$state/identity.json" ] || [ -L "$state/identity.json" ]; then
    current=$(runuser -u "$account" -- "$binary" --state-dir "$state" status) ||
        die "the existing identity or journal could not be verified. Preserve the state and reconcile it locally."
    if [ -n "$dev" ]; then
        printf '%s\n' "$current" | grep -Fq '"dev": true' || die "the existing identity has a different mode"
    else
        printf '%s\n' "$current" | grep -Fq '"dev": false' || die "the existing identity has a different mode"
        normalized=${origin%/}
        printf '%s\n' "$current" | grep -Fq "\"origin\": \"$normalized\"," ||
            die "the existing identity has a different API origin"
    fi
    progress "Using the existing enrollment and journal."
else
    [ ! -e "$state/journal.json" ] && [ ! -e "$state/approvals.json" ] ||
        die "state from an earlier enrollment exists. Preserve it and follow the replacement procedure."
    tty_state=$(stty -g </dev/tty) || die "enrollment requires an interactive terminal"
    stty -echo </dev/tty
    printf '%s' "Enrollment code: " >/dev/tty
    IFS= read -r code </dev/tty || die "could not read the enrollment code"
    stty "$tty_state" </dev/tty
    tty_state=
    printf '\n' >/dev/tty
    progress "Enrolling the service account..."
    if [ -n "$dev" ]; then
        printf '%s\n' "$code" | runuser -u "$account" -- "$binary" --dev --state-dir "$state" enroll ||
            die "enrollment failed. For an expired or lost response, request a replacement credential."
    else
        printf '%s\n' "$code" | runuser -u "$account" -- "$binary" --state-dir "$state" enroll --api "$origin" ||
            die "enrollment failed. For an expired or lost response, request a replacement credential."
    fi
    unset code
fi

progress "Enabling and starting the service..."
systemctl daemon-reload
systemctl enable --now commandsmanager-runner.service || die "could not start the service. Check journalctl -u commandsmanager-runner."
systemctl is-active --quiet commandsmanager-runner.service || die "the service is inactive. Check journalctl -u commandsmanager-runner."
systemctl --no-pager --lines=0 status commandsmanager-runner.service
progress "The systemd service is running. Ask the workspace Owner to confirm that this Runner is online with a recent API contact."
progress "After the workspace Owner assigns actions, review them with sudo cm-runner actions review."
