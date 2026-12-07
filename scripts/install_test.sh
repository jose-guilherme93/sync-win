#!/usr/bin/env bash
# Tests for the installer's remote-session guard.
#
# These are the cases that were missing when a maintenance install was started
# from a SyncWin remote terminal: it stopped the agent that carried the
# terminal, the session died, and the rollback deleted the unit. A device whose
# only way in was that terminal could not be reached again.
#
# The functions are exercised by sourcing install.sh, which installs nothing
# when it is sourced.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAILURES=0
WORK="$(mktemp -d)"
cleanup_work() { rm -rf "$WORK"; }
trap cleanup_work EXIT

# shellcheck source=/dev/null
source "$HERE/install.sh"

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    FAILURES=$((FAILURES + 1))
}

pass() {
    printf 'ok: %s\n' "$*"
}

assert_true() {
    local description="$1"
    shift
    if "$@"; then pass "$description"; else fail "$description"; fi
}

assert_false() {
    local description="$1"
    shift
    if "$@" >/dev/null 2>&1; then fail "$description"; else pass "$description"; fi
}

# --- install_must_detach -----------------------------------------------------

unset SYNCWIN_REMOTE_SESSION SYNCWIN_DETACHED
assert_false "a local install runs in the foreground" install_must_detach

SYNCWIN_REMOTE_SESSION="ticket-123"
assert_true "an install inside a remote session detaches" install_must_detach

SYNCWIN_DETACHED=1
assert_false "the detached run does not detach again" install_must_detach

SYNCWIN_DETACHED=0
assert_true "any value other than 1 does not count as detached" install_must_detach
unset SYNCWIN_REMOTE_SESSION SYNCWIN_DETACHED

# --- install_detach_argv -----------------------------------------------------

SYNCWIN_SERVER="http://sync-win.local:8080"
SYNCWIN_TOKEN="tok-abc"
SUDO_USER="alice"
mapfile -t argv < <(install_detach_argv "/run/syncwin-install-1.sh" "syncwin-install-1")

[ "${argv[0]}" = "systemd-run" ] \
    && pass "the detached command is systemd-run" \
    || fail "the detached command is systemd-run"

grep -qx -- "--collect" <<<"$(printf '%s\n' "${argv[@]}")" \
    && pass "the transient unit is collected after it ends" \
    || fail "the transient unit is collected after it ends"

grep -qx -- "--unit=syncwin-install-1" <<<"$(printf '%s\n' "${argv[@]}")" \
    && pass "the unit is named so journalctl can follow it" \
    || fail "the unit is named so journalctl can follow it"

grep -qx -- "--setenv=SYNCWIN_DETACHED=1" <<<"$(printf '%s\n' "${argv[@]}")" \
    && pass "the detached run is marked as detached" \
    || fail "the detached run is marked as detached"

grep -qx -- "--setenv=SUDO_USER=alice" <<<"$(printf '%s\n' "${argv[@]}")" \
    && pass "the operator's account still becomes the remote-access target" \
    || fail "the operator's account still becomes the remote-access target"

[ "${argv[${#argv[@]} - 2]}" = "bash" ] && [ "${argv[${#argv[@]} - 1]}" = "/run/syncwin-install-1.sh" ] \
    && pass "the staged installer is the command, not a shell string" \
    || fail "the staged installer is the command, not a shell string"

# A hostile value must stay one argv element, never become shell input.
SYNCWIN_SERVER='http://x; touch /tmp/pwned'
mapfile -t argv < <(install_detach_argv "/run/i.sh" "u")
if printf '%s\n' "${argv[@]}" | grep -qxF -- "--setenv=SYNCWIN_SERVER=$SYNCWIN_SERVER"; then
    pass "a semicolon in a value stays inside one argument"
else
    fail "a semicolon in a value stays inside one argument"
fi

# --- the detached run must inherit every choice the operator made ------------
#
# SYNCWIN_DETACH_PASSTHROUGH is written by hand, and a name in it that the
# script never reads drops the operator's choice silently: the foreground run
# hands systemd-run a variable nobody looks at, and the detached run falls back
# to its default. SYNCWIN_INSTALL_LYNIS was exactly that, for the real variable
# SYNCWIN_LYNIS, so a device installed from a remote terminal got Lynis after
# the operator declined it. These cases fail if either direction regresses.

assert_passthrough() {
    local name="$1" value="$2" had=0 previous=""
    if declare -p "$name" >/dev/null 2>&1; then
        had=1
        previous="${!name}"
    fi
    export "$name=$value"
    mapfile -t argv < <(install_detach_argv "/run/i.sh" "u")
    if printf '%s\n' "${argv[@]}" | grep -qxF -- "--setenv=${name}=${value}"; then
        pass "the detached run inherits $name"
    else
        fail "the detached run drops $name"
    fi
    if [ "$had" = "1" ]; then export "$name=$previous"; else unset "$name"; fi
}

assert_passthrough SYNCWIN_SERVER "https://sync.example"
assert_passthrough SYNCWIN_TOKEN "tok"
assert_passthrough SYNCWIN_USER "syncwin-alt"
assert_passthrough SYNCWIN_GROUP "syncwin-alt"
assert_passthrough SYNCWIN_AUTO_UPDATE "0"
assert_passthrough SYNCWIN_SSH_ON_INSTALL "0"
assert_passthrough SYNCWIN_LYNIS "0"
assert_passthrough AUTO_INSTALL_DEPS "1"
assert_passthrough SUDO_USER "alice"

for name in $SYNCWIN_DETACH_PASSTHROUGH; do
    # One occurrence is the list itself; a real variable is read somewhere too.
    if [ "$(grep -c "$name" "$HERE/install.sh")" -gt 1 ]; then
        pass "$name is read by the installer, not only passed"
    else
        fail "$name is passed to the detached run but never read"
    fi
done

unset SYNCWIN_SERVER SYNCWIN_TOKEN SYNCWIN_USER SYNCWIN_GROUP \
    SYNCWIN_AUTO_UPDATE SYNCWIN_SSH_ON_INSTALL SYNCWIN_LYNIS AUTO_INSTALL_DEPS SUDO_USER

# --- a reinstall that disables updates must disarm the previous install ------
#
# SYNCWIN_AUTO_UPDATE=0 used to print a warning and return, leaving the timer
# and path unit from the earlier install enabled: the device kept updating
# against the operator's choice, and readiness reported a healthy updater.

FAKE_BIN="$WORK/bin"
SYSTEMCTL_LOG="$WORK/systemctl.log"
mkdir -p "$FAKE_BIN"
cat > "$FAKE_BIN/systemctl" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$SYSTEMCTL_LOG"
exit 0
EOF
chmod +x "$FAKE_BIN/systemctl"

SYNCWIN_UPDATE_SERVICE_FILE="$WORK/update.service"
SYNCWIN_UPDATE_TIMER_FILE="$WORK/update.timer"
SYNCWIN_UPDATE_PATH_FILE="$WORK/update.path"
: > "$SYNCWIN_UPDATE_SERVICE_FILE"
: > "$SYNCWIN_UPDATE_TIMER_FILE"
: > "$SYNCWIN_UPDATE_PATH_FILE"
: > "$SYSTEMCTL_LOG"
SYNCWIN_AUTO_UPDATE=0
PATH="$FAKE_BIN:$PATH" install_auto_update >/dev/null 2>&1

if [ ! -e "$SYNCWIN_UPDATE_TIMER_FILE" ] && [ ! -e "$SYNCWIN_UPDATE_PATH_FILE" ] && [ ! -e "$SYNCWIN_UPDATE_SERVICE_FILE" ]; then
    pass "disabling updates removes the updater units"
else
    fail "disabling updates leaves updater units behind"
fi
if grep -q -- "disable --now sync-win-agent-update.timer" "$SYSTEMCTL_LOG" \
    && grep -q -- "disable --now sync-win-agent-update.path" "$SYSTEMCTL_LOG"; then
    pass "disabling updates disables the timer and the path unit"
else
    fail "disabling updates leaves the timer or path unit enabled"
fi

# Readiness must not report a missing updater the operator asked not to have.
printf '[Service]\nSupplementaryGroups=systemd-journal\n' > "$WORK/agent.service"
SYNCWIN_SERVICE_FILE="$WORK/agent.service"
: > "$SYSTEMCTL_LOG"
readiness_output="$(PATH="$FAKE_BIN:$PATH" verify_agent_readiness 2>&1 || true)"
if grep -q "enable" "$SYSTEMCTL_LOG"; then
    fail "readiness tries to enable an updater that was disabled on purpose"
else
    pass "readiness leaves a deliberately disabled updater alone"
fi
case "$readiness_output" in
    *"will not work"*) fail "readiness claims the Logs screen will not work when updates are disabled" ;;
    *) pass "readiness stays quiet when updates are disabled" ;;
esac

SYNCWIN_AUTO_UPDATE=1
unset SYNCWIN_SERVICE_FILE SYNCWIN_UPDATE_SERVICE_FILE SYNCWIN_UPDATE_TIMER_FILE SYNCWIN_UPDATE_PATH_FILE

# --- install_detach_env_safe -------------------------------------------------

SYNCWIN_SERVER="http://ok"
assert_true "single-line values are accepted" install_detach_env_safe

SYNCWIN_SERVER=$'http://ok\n--unit=evil'
assert_false "a newline in a value is refused" install_detach_env_safe

SYNCWIN_SERVER=$'http://ok\r--unit=evil'
assert_false "a carriage return in a value is refused" install_detach_env_safe

unset SYNCWIN_SERVER SYNCWIN_TOKEN SUDO_USER

# --- the install cannot be driven by the marker ------------------------------
#
# The marker only changes how the installer runs. It must not be usable to skip
# a step, and it must not appear in the detach list of privileges.

grep -q 'SYNCWIN_REMOTE_SESSION' "$HERE/install.sh" \
    && pass "the installer reads the session marker" \
    || fail "the installer reads the session marker"

if grep -n 'SYNCWIN_REMOTE_SESSION' "$HERE/install.sh" | grep -qv 'install_must_detach\|^\s*#'; then
    # Any other use means the marker reached logic that changes what is installed.
    if grep -n 'SYNCWIN_REMOTE_SESSION' "$HERE/install.sh" | grep -q 'step\|exit 0'; then
        fail "the session marker must not bypass install steps"
    else
        pass "the session marker does not bypass install steps"
    fi
else
    pass "the session marker is read only by the guard"
fi

printf '\n'
if [ "$FAILURES" -gt 0 ]; then
    printf '%d installer guard test(s) failed\n' "$FAILURES" >&2
    exit 1
fi
printf 'installer guard tests passed\n'
