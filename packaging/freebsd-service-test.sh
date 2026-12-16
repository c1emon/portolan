#!/bin/sh
# Run only after pkg add on a disposable FreeBSD VM with no local deployment.
set -eu

config=/usr/local/etc/portolan
data=/var/db/portolan-agent
pidfile=/var/run/portolan_agent.pid
test ! -e "$config"
test ! -e "$data"
test ! -e "$pidfile"
pw groupadd portolan-agent
pw useradd portolan-agent -g portolan-agent -d /nonexistent -s /usr/sbin/nologin
mkdir -m 0755 "$config"
install -d -m 0700 -o portolan-agent -g portolan-agent "$data"
umask 027
cat > "$config/agent.json" <<JSON
{
  "source": "test-file",
  "provider": "file",
  "controller": "http://127.0.0.1:1",
  "credentialRef": "REPORT_OUT",
  "database": "$data/test.db",
  "path": "$config/services.yaml"
}
JSON
printf 'backends: []\npublications: []\n' > "$config/services.yaml"
printf 'REPORT_OUT=test-only\nPATH=invalid\n' > "$config/agent.env"
chgrp portolan-agent "$config/agent.json" "$config/agent.env" "$config/services.yaml"

# Invalid input must fail the service command itself, even after a valid line.
if service portolan_agent onestart; then
    echo 'Invalid environment accepted' >&2
    exit 1
fi
test ! -e "$pidfile"
test ! -e "$data/test.db"
printf 'REPORT_OUT=test-only\n' > "$config/agent.env"

script=/usr/local/etc/rc.d/portolan_agent
fixture=$(mktemp /usr/local/portolan-test.XXXXXXXX)
trap 'unlink "$fixture"' EXIT
# Exercise the shared wait loop without depending on scheduler timing.
sed -n '/^_portolan_wait() {/,/^}/p' "$script" > "$fixture"
(
    . "$fixture"
    ticks=0
    sleep() { ticks=$((ticks + 1)); }
    ready() { [ "$ticks" -eq 2 ]; }
    _portolan_wait 2 ready
    _portolan_wait 0 ready
    ticks=0
    if _portolan_wait 1 ready; then exit 1; fi
    test "$ticks" -eq 1
)

# Suspend a copy of the child just before it validates the environment.
sed -e 's|/usr/local/etc/rc.d/"$name" --exec|'"$fixture"' --exec|' \
    -e '/^    _portolan_exec$/i\
    echo "$$" > /var/db/portolan-agent/suspended.pid\
    kill -STOP "$$"
' "$script" > "$fixture"
chmod 0755 "$fixture"
if "$fixture" onestart; then exit 1; fi
child=$(cat "$data/suspended.pid")
if kill -0 "$child" 2>/dev/null; then exit 1; fi
test ! -e "$pidfile"
test ! -e "$data/test.db"
for f in /var/run/portolan_agent.start.*; do test ! -e "$f"; done

# Deliberately leave no grace period between commands.
service portolan_agent onestart
service portolan_agent onestop
test ! -e "$pidfile"
service portolan_agent onestart
service portolan_agent onestatus
for round in 1 2 3; do
    previous=$(cat "$pidfile")
    service portolan_agent onerestart
    service portolan_agent onestatus
    test "$(cat "$pidfile")" != "$previous"
    if kill -0 "$previous" 2>/dev/null; then exit 1; fi
done
service portolan_agent onestop
test ! -e "$pidfile"
if service portolan_agent onestatus; then exit 1; fi
