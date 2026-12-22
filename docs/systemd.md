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
sudo chown --reference=/var/lib/sluice/edge/. \
  /var/lib/sluice/edge/reverse-server.crt /var/lib/sluice/edge/reverse-server.key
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

## Rolling back to the v0.1.0 unit

The new unit also runs the v0.1.0 binary, so to go back to an older sluice,
replace only `/usr/local/bin/sluice` and leave the rest alone.

To go back to the old unit file, undo the migration first. That unit runs
sluice as a user that cannot read a root-only config, and in `/`, where plain
certificate names point at nothing, so a migrated instance would restart in a
loop. `forward`, `tls entry`, and `reverse client` instances need steps 1, 3
(only the `chmod`), and 5.

1. Stop the instance: `sudo systemctl stop sluice@edge`.
2. Move the pair back and make it readable:

   ```bash
   sudo mv /var/lib/sluice/edge/reverse-server.crt /var/lib/sluice/edge/reverse-server.key /etc/sluice/
   sudo chown root:root /etc/sluice/reverse-server.crt /etc/sluice/reverse-server.key
   sudo chmod 644 /etc/sluice/reverse-server.crt /etc/sluice/reverse-server.key
   ```

3. In `/etc/sluice/edge.json`, change `certFile` and `keyFile` back to
   `/etc/sluice/reverse-server.crt` and `/etc/sluice/reverse-server.key`, then
   run `sudo chmod 644 /etc/sluice/edge.json`.

   Every local user can now read the key and any token in the config. The old
   unit needs that; it is a reason to stay on the new one.
4. Check that both files are in `/etc/sluice`, then remove the empty state
   directory, so that a later migration starts fresh:

   ```bash
   sudo ls -l /etc/sluice/reverse-server.crt /etc/sluice/reverse-server.key
   sudo systemctl clean --what=state sluice@edge
   ```

   **`systemctl clean --what=state` permanently deletes everything in
   `/var/lib/sluice/edge`.** If the key is still there it is gone, and every
   peer that pinned its certificate has to be given a new one.
5. Install the old unit and start:

   ```bash
   sudo install -m644 sluice@.service.v0.1.0 /etc/systemd/system/sluice@.service
   sudo systemctl daemon-reload
   sudo systemctl start sluice@edge
   ```

## Removing an instance

```bash
sudo systemctl disable --now sluice@edge
sudo rm /etc/sluice/edge.json /etc/sluice/edge.cmd
```

This leaves the certificate and key in `/var/lib/sluice/edge`. Delete them only
if the instance is never coming back, or after copying them somewhere safe:
**this cannot be undone, and peers that pinned the certificate will refuse a
new one.**

```bash
sudo systemctl clean --what=state sluice@edge
```
