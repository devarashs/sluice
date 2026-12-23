#!/usr/bin/env bash
# Runs real sluice instances from the shipped systemd unit and the shipped
# example configs, on a host with a running systemd. CI runs it on Ubuntu.
#
#   sudo test/systemd/smoke.sh path/to/sluice path/to/v0.1.0/sluice@.service
#
# The second argument is the unit shipped with v0.1.0, for the rollback test.
#
# It installs into /usr/local/bin, /etc/systemd/system, and /etc/sluice, so
# run it on a throwaway machine. It refuses to start if /etc/sluice exists.
set -euo pipefail

binary=$1
old_unit=$2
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
  install -m 0600 "$work/config.json" "$etc/$1.json"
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
systemd-analyze verify --recursive-errors=no sluice@reverse-server.service ||
  fail "systemd-analyze verify"

echo "== generated keys are private to the instance"
for key in reverse-server/reverse-server.key tls-receiver/receiver.key; do
  mode=$(stat -L -c %a "/var/lib/sluice/$key")
  [ "$mode" = 600 ] || fail "$key has mode $mode, want 600"
done
if runuser -u nobody -- cat /var/lib/sluice/tls-receiver/receiver.key >/dev/null 2>&1; then
  fail "another user can read the receiver key"
fi

echo "== clients on the same host, and a port below 1024"
cp /var/lib/sluice/reverse-server/reverse-server.crt /var/lib/sluice/tls-receiver/receiver.crt "$etc/"
chmod 0644 "$etc"/*.crt
add_instance reverse-client "reverse client" reverse-client.json \
  '.serverAddr = "127.0.0.1:9000" | .bindings = [{publicAddr: "127.0.0.1:18080", targetAddr: "127.0.0.1:10002"}]'
add_instance tls-entry "tls entry" tls-entry.json \
  '.listenAddr = "127.0.0.1:81" | .receiverAddr = "127.0.0.1:9443"'
start reverse-client
start tls-entry
expect_page 127.0.0.1:18080
expect_page 127.0.0.1:81

echo "== a restart keeps the certificate the clients pinned"
systemctl restart sluice@tls-receiver sluice@reverse-server
wait_ready tls-receiver
wait_ready reverse-server
cmp /var/lib/sluice/tls-receiver/receiver.crt "$etc/receiver.crt" || fail "receiver certificate changed"
cmp /var/lib/sluice/reverse-server/reverse-server.crt "$etc/reverse-server.crt" || fail "reverse server certificate changed"
expect_page 127.0.0.1:18080
expect_page 127.0.0.1:81

echo "== forward"
add_instance forward forward forward.json '.targetAddr = "127.0.0.1:10002"'
start forward
expect_page 127.0.0.1:8080

echo "== migration from the v0.1.0 layout, as in docs/systemd.md"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 30 \
  -subj /CN=sluice -keyout "$etc/old.key" -out "$etc/old.crt" 2>/dev/null
chmod 0600 "$etc/old.key"
cp "$etc/old.crt" "$work/old.crt"
add_instance old "tls receiver" tls-receiver.json \
  '.listenAddr = "127.0.0.1:19443" | .admin.listenAddr = "127.0.0.1:9810" | .certFile = "old.crt" | .keyFile = "old.key"'
install -d -m700 /var/lib/sluice/old
mv "$etc/old.crt" "$etc/old.key" /var/lib/sluice/old/
start old
cmp /var/lib/sluice/old/old.crt "$work/old.crt" || fail "migration replaced the certificate"

echo "== an old config whose key the service user can read still works in place"
cp /var/lib/sluice/old/old.crt "$etc/inplace.crt"
cp /var/lib/sluice/old/old.key "$etc/inplace.key"
chmod 0644 "$etc/inplace.crt" "$etc/inplace.key"
add_instance inplace "tls receiver" tls-receiver.json \
  '.listenAddr = "127.0.0.1:19444" | .admin.listenAddr = "127.0.0.1:9811" | .certFile = "/etc/sluice/inplace.crt" | .keyFile = "/etc/sluice/inplace.key"'
start inplace

echo "== nothing crashed along the way, and every instance stops cleanly"
for name in "${instances[@]}"; do
  restarts=$(systemctl show -p NRestarts --value "sluice@$name")
  [ "$restarts" = 0 ] || fail "$name restarted $restarts times"
  systemctl stop "sluice@$name"
  result=$(systemctl show -p Result --value "sluice@$name")
  [ "$result" = success ] || fail "$name stopped with result $result"
done

echo "== removing an instance deletes its state"
systemctl clean --what=state sluice@tls-receiver
[ ! -e /var/lib/sluice/tls-receiver/receiver.key ] || fail "clean left the receiver key"

echo "== rollback to the v0.1.0 unit, as in docs/systemd.md"
mv /var/lib/sluice/old/old.crt /var/lib/sluice/old/old.key "$etc/"
chown root:root "$etc/old.crt" "$etc/old.key"
chmod 644 "$etc/old.crt" "$etc/old.key"
jq '.certFile = "/etc/sluice/old.crt" | .keyFile = "/etc/sluice/old.key"' "$etc/old.json" > "$work/config.json"
install -m 0644 "$work/config.json" "$etc/old.json"
systemctl clean --what=state sluice@old
install -m 0644 "$old_unit" /etc/systemd/system/sluice@.service
systemctl daemon-reload
start old
cmp "$etc/old.crt" "$work/old.crt" || fail "rollback replaced the certificate"

echo "PASS"
