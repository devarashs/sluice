#!/usr/bin/env bash
# Runs real sluice instances from the shipped systemd unit and the shipped
# example configs, on a host with a running systemd. CI runs it on Ubuntu.
#
#   sudo test/systemd/smoke.sh path/to/sluice
#
# It installs into /usr/local/bin, /etc/systemd/system, and /etc/sluice, so
# run it on a throwaway machine. It refuses to start if /etc/sluice exists.
set -euo pipefail

binary=$1
repo=$(cd "$(dirname "$0")/../.." && pwd)
etc=/etc/sluice
instances=()
work=$(mktemp -d)
web_pid=

if [ -e "$etc" ]; then
  echo "$etc already exists; this test needs a machine without sluice" >&2
  exit 1
fi

fail() {
  echo "FAIL: $*" >&2
  for name in "${instances[@]}"; do
    systemctl status --no-pager --lines=0 "sluice@$name" >&2 || true
    journalctl --no-pager --lines=20 -u "sluice@$name" >&2 || true
  done
  exit 1
}

cleanup() {
  for name in "${instances[@]}"; do
    systemctl stop "sluice@$name" || true
  done
  if [ -n "$web_pid" ]; then kill "$web_pid" || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

# add_instance NAME COMMAND EXAMPLE [JQ_FILTER] installs an example config for
# one instance, changing only what the filter changes.
add_instance() {
  jq "${4:-.}" "$repo/examples/$3" > "$work/config.json"
  install -m 0644 "$work/config.json" "$etc/$1.json"
  echo "SLUICE_CMD=$2" > "$etc/$1.cmd"
  instances+=("$1")
}

# wait_ready NAME waits until the instance answers ready on its own admin
# address. A crash loop never gets there.
wait_ready() {
  local admin
  admin=$(jq -r .admin.listenAddr "$etc/$1.json")
  for _ in $(seq 50); do
    if systemctl is-active --quiet "sluice@$1" &&
      curl --silent --fail --max-time 2 --output /dev/null "http://$admin/readyz"; then
      echo "ok: $1 is ready on $admin"
      return
    fi
    sleep 0.2
  done
  fail "$1 did not become ready on $admin"
}

start() {
  systemctl start "sluice@$1" || fail "$1 did not start"
  wait_ready "$1"
}

expect_page() {
  local got
  got=$(curl --silent --show-error --max-time 10 --retry 10 --retry-all-errors --retry-delay 1 "http://$1/") ||
    fail "no answer through $1"
  [ "$got" = "hello from the target" ] || fail "unexpected answer through $1: $got"
  echo "ok: traffic flows through $1"
}

install -m 0755 "$binary" /usr/local/bin/sluice
install -m 0644 "$repo/examples/sluice@.service" /etc/systemd/system/sluice@.service
install -d -m 0755 "$etc"
systemctl daemon-reload

mkdir "$work/www"
echo "hello from the target" > "$work/www/index.html"
python3 -m http.server 10002 --bind 127.0.0.1 --directory "$work/www" >/dev/null 2>&1 &
web_pid=$!

echo "== two server modes side by side, unmodified examples"
add_instance reverse-server "reverse server" reverse-server.json
add_instance tls-receiver "tls receiver" tls-receiver.json
start reverse-server
start tls-receiver
wait_ready reverse-server

echo "PASS"
