# Running sluice under systemd

[`examples/sluice@.service`](../examples/sluice@.service) is a template: one
instance per config file. It needs systemd 247 or newer, which Debian 11 and
Ubuntu 22.04 already have.

## Set up an instance

The instance name picks the files. For an instance called `edge`:

```bash
sudo install -Dm644 sluice@.service /etc/systemd/system/sluice@.service
sudo mkdir -p /etc/sluice
sudo install -m600 edge.json /etc/sluice/edge.json
echo 'SLUICE_CMD=reverse server' | sudo tee /etc/sluice/edge.cmd
sudo systemctl daemon-reload
sudo systemctl enable --now sluice@edge
```

| Path | What | Who reads it |
| --- | --- | --- |
| `/etc/sluice/edge.json` | the config; may hold a token | root only is enough |
| `/etc/sluice/edge.cmd` | the subcommand, `SLUICE_CMD=...` | root only is enough |
| `/etc/sluice/*.crt` | certificates this host pins (`pinnedCertFile`) | everyone; they are public |
| `/var/lib/sluice/edge/` | the instance's own certificate and key | the instance and root |

Each instance runs as its own temporary user, which cannot write to
`/etc/sluice`. It can write to `/var/lib/sluice/edge`, which systemd creates,
keeps between restarts, and makes the working directory. So give `certFile` and
`keyFile` as plain file names, as the examples do, and the pair generated on
first start lands there. To copy the certificate to the other host:

```bash
sudo cat /var/lib/sluice/edge/reverse-server.crt
```

## Several instances on one host

Repeat the steps with another name. Two things must differ between instances:

- `admin.listenAddr`. The default is `127.0.0.1:9800` for every mode, and an
  instance that cannot bind its admin address does not start. The example
  configs use 9800 to 9804, one per mode; give a second instance of the same
  mode a port of its own, or set `"admin": { "disabled": true }`.
- the addresses it listens on for traffic.

## Use your own certificate

Put the pair in the state directory before the first start. systemd hands the
directory and everything in it to the instance's user:

```bash
sudo install -d -m700 /var/lib/sluice/edge
sudo install -m600 my.crt /var/lib/sluice/edge/reverse-server.crt
sudo install -m600 my.key /var/lib/sluice/edge/reverse-server.key
sudo systemctl start sluice@edge
```

If the instance has already run, give new files to its user yourself:

```bash
sudo chown --reference=/var/lib/sluice/edge/. /var/lib/sluice/edge/reverse-server.*
```

## Moving from the v0.1.0 unit

The v0.1.0 unit pointed `certFile` and `keyFile` at `/etc/sluice`. The new unit
mounts that directory read-only, but still reads from it, so an instance whose
key its user can already read keeps working unchanged. `forward`, `tls entry`,
and `reverse client` instances need nothing beyond the new unit file.

Move the pair of a `tls receiver` or `reverse server` so the key can be
private. Peers pin the exact certificate, so move the existing files: if the
instance starts without them it generates a new pair, and every peer refuses it
until it has the new certificate.

1. Stop the instance and create its state directory:

   ```bash
   sudo systemctl stop sluice@edge
   sudo install -d -m700 /var/lib/sluice/edge
   ```

2. Move the pair, under the names your config uses:

   ```bash
   sudo mv /etc/sluice/reverse-server.crt /etc/sluice/reverse-server.key /var/lib/sluice/edge/
   ```

3. In `/etc/sluice/edge.json`, change `certFile` and `keyFile` to the plain
   file names, `reverse-server.crt` and `reverse-server.key`. The config no
   longer has to be readable by everyone:

   ```bash
   sudo chmod 600 /etc/sluice/edge.json
   ```

4. Install the new unit and start:

   ```bash
   sudo install -m644 sluice@.service /etc/systemd/system/sluice@.service
   sudo systemctl daemon-reload
   sudo systemctl start sluice@edge
   ```

5. Check that the log says `loaded certificate`, not `generated a new
   certificate`: `journalctl -u sluice@edge -n 20`.

If you had made `/etc/sluice` writable for the old unit, return it to root:
`sudo chown root:root /etc/sluice && sudo chmod 755 /etc/sluice`.
