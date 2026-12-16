# Installing Portolan

Choose one artifact from the [GitHub Release](https://github.com/c1emon/portolan/releases) and download its `SHA256SUMS` into the same empty directory. The examples use tag `v0.5.1`. Substitute the version and architecture you selected.

| Platform | Artifact | Executable |
| --- | --- | --- |
| Debian or Ubuntu, amd64 or arm64 | `portolan_0.5.1_amd64.deb` or `portolan_0.5.1_arm64.deb` | `/usr/bin/portolan` |
| Linux, amd64 or arm64 | `portolan_0.5.1_linux_amd64.tar.gz` or `portolan_0.5.1_linux_arm64.tar.gz` | `./portolan` after extraction |
| FreeBSD 15.1 amd64 | `portolan-0.5.1-freebsd15-amd64.pkg` | `/usr/local/bin/portolan` |

Check `command -v portolan` and inspect the destination before installation. A manually copied executable can be overwritten or shadow a package in your PATH. Check file ownership with `dpkg -S /usr/bin/portolan` or `pkg which /usr/local/bin/portolan`. Back up unmanaged binaries before replacing them. Use the owning package manager for managed files.

From v0.5.1 the native packages install the executable and two disabled service definitions. They do not create accounts, start or restart services, or manage your configuration or state. For an existing installation, follow [switching and rollback](#switching-and-rollback) before installing. See also the [migration contract](publisher-contract.md#协同升级与退役) and [listener rules](configuration.md#controller-listeners).

## Debian and Ubuntu

Match the package to `dpkg --print-architecture`. Verify that the chosen file reports `OK` before continuing. Run the installation command as root.

```sh
sha256sum --check --ignore-missing SHA256SUMS
apt install ./portolan_0.5.1_amd64.deb
/usr/bin/portolan version
```

### systemd

The units in `/usr/lib/systemd/system` run from `/` with `Restart=no`. Prepare only the roles you need. For new accounts run the corresponding commands as root, skipping existing accounts after checking them.

```sh
useradd --system --user-group --no-create-home --shell /usr/sbin/nologin portolan
useradd --system --user-group --no-create-home --shell /usr/sbin/nologin portolan-agent
install -d -m 0755 /etc/portolan
install -d -m 0700 -o portolan -g portolan /var/lib/portolan-controller
install -d -m 0700 -o portolan-agent -g portolan-agent /var/lib/portolan-agent
```

Put `controller.json` and `agent.json` in `/etc/portolan`. For a fresh installation use separate database files in the respective directories above. See [configuration](configuration.md) for the required fields. In `/etc/portolan/controller.env`, for example, use systemd EnvironmentFile syntax. Single quotes preserve spaces and special characters inside the quotes. The quotes themselves are removed. Unquoted leading and trailing whitespace is stripped. No shell substitutions run.

```ini
PORTOLAN_ADMIN_TOKEN=replace-with-distinct-admin-token
CF_DNS_TOKEN='replace with the API token'
REPORT_IN=replace-with-source-token
```

For a File Agent, put only its reporting token in `/etc/portolan/agent.env`.

```ini
REPORT_OUT=replace-with-source-token
```

Keep the admin token exclusively with the Controller and authorized management clients. Never put it in an Agent environment. After the permission and migration checks below, run the relevant commands. Enable only after verifying the running instance.

```sh
systemctl daemon-reload
systemctl start portolan-controller
systemctl status portolan-controller
systemctl start portolan-agent
systemctl status portolan-agent
systemctl enable portolan-controller
systemctl enable portolan-agent
```

Use `systemctl stop portolan-agent` to stop just the Agent. Inspect failures with `journalctl -u portolan-agent`. Substitute `portolan-controller` for the Controller.

## Linux manual deployment

Choose amd64 for x86_64 or arm64 for aarch64. Verify the archive, extract it into a new directory and run it directly. The archive contains the same executable as the matching Debian package.

```sh
sha256sum --check --ignore-missing SHA256SUMS &&
  mkdir portolan-0.5.1 &&
  tar -xzf portolan_0.5.1_linux_amd64.tar.gz -C portolan-0.5.1 &&
  cd portolan-0.5.1 &&
  ./portolan version
```

Keep this directory or copy the executable to an unmanaged location. Point your service at the chosen absolute path. Keep the old binary and compatible configuration and state available for rollback.

## FreeBSD

The v0.5.1 package targets FreeBSD 15.1 amd64, ABI `FreeBSD:15:amd64`. Check the release notes for the target of later versions. A successful FreeBSD installation test covers that FreeBSD environment only. OPNsense appliance compatibility requires separate testing. The package supplies no OPNsense plugin or package repository.

Compare the printed digest with the matching entry in `SHA256SUMS` before running `pkg add` as root.

```sh
sha256 -q portolan-0.5.1-freebsd15-amd64.pkg
pkg add ./portolan-0.5.1-freebsd15-amd64.pkg
/usr/local/bin/portolan version
```

### FreeBSD rc.d

For new roles, create the corresponding accounts and directories as root. Check any existing accounts and directories first. Leave existing ownership intact.

```sh
pw groupadd portolan
pw useradd portolan -g portolan -d /nonexistent -s /usr/sbin/nologin
pw groupadd portolan-agent
pw useradd portolan-agent -g portolan-agent -d /nonexistent -s /usr/sbin/nologin
install -d -m 0755 /usr/local/etc/portolan
install -d -m 0700 -o portolan -g portolan /var/db/portolan-controller
install -d -m 0700 -o portolan-agent -g portolan-agent /var/db/portolan-agent
```

Use `/usr/local/etc/portolan/{controller,agent}.json` and separate database paths in the respective directories above for a fresh install. Put each role's variables in its own file in the same configuration directory. For example, in `controller.env` use

```ini
PORTOLAN_ADMIN_TOKEN=replace-with-distinct-admin-token
CF_DNS_TOKEN=replace with the API token
REPORT_IN=replace-with-source-token
```

For a File Agent, put only its reporting token in `/usr/local/etc/portolan/agent.env`. Keep the admin token exclusively with the Controller and authorized management clients.

```ini
REPORT_OUT=replace-with-source-token
```

Use one literal assignment per line. Empty lines and lines beginning with `#` are skipped. Everything after the first equals sign is data, including spaces, quotes, further equals signs and `$(...)`. Do not use shell quoting, `export` or inline comments. Names must match `^[A-Za-z_][A-Za-z0-9_]*$`. The names `PATH IFS ENV BASH_ENV CDPATH SHELLOPTS BASHOPTS HOME SHELL LANG NLSPATH` and prefixes `LD_`, `LC_`, `_portolan_` are reserved. Invalid lines prevent startup. Check the role, line number and reason in syslog.

Both rc.conf switches default to NO. After the checks below, use the commands for each desired role. A successful start confirms the process identity. Check application health and logs before enabling at boot. A startup timeout cancels that launch. If the script cannot confirm cleanup or shutdown, check status, syslog and the reported PID files before retrying. Never delete a live supervisor's PID file.

```sh
service portolan_controller onestart
service portolan_controller onestatus
service portolan_agent onestart
service portolan_agent onestatus
sysrc portolan_controller_enable=YES
sysrc portolan_agent_enable=YES
```

Use `service portolan_agent onestop` to stop just the Agent. Substitute `portolan_controller` for the Controller. Both run from `/`. After a failure, correct the cause and explicitly start the affected role again.

## Permissions and credentials

Use distinct nonzero UIDs and separate primary groups. Check `id portolan` and `id portolan-agent`, including supplemental groups. Give root ownership of each JSON, environment file, certificate and private key with mode 0640 and only the corresponding role's group. Use a protected editor. Omit the environment file only when no credentials are needed. Keep credentials out of global environments, arguments and logs.

Before starting, check access as each account. For example, on Linux run `runuser -u portolan -- test -r /etc/portolan/controller.json` and on FreeBSD run `su -m portolan -c 'test -r /usr/local/etc/portolan/controller.json'` from a root sh session. Repeat for required files and both users. Check directory traversal, data directory write access and read/write access to any existing database. Check that each user cannot read the other role's private files or database, write its directory or modify service definitions. Stop if UIDs overlap, isolation fails or the databases resolve to the same file (compare device and inode). Fix only the affected paths and recheck. Never recursively change ownership of an existing tree.

### Rotation

JSON references are variable names. For example, a Cloudflare connection can use `"credentialRef":"CF_DNS_TOKEN"`. JSON reload does not refresh the environment. After changing a third-party token or Nacos password restart only the consumer, e.g. `systemctl restart portolan-controller` or `service portolan_controller onerestart` for Cloudflare. Check that the other PID stayed unchanged.

For a shared reporting token, use e.g. `"sourceCredentials":{"one-file":"REPORT_IN"}` on the Controller and `"source":"one-file","credentialRef":"REPORT_OUT"` on the Agent. Write the same new value in both environment files. Restart the Controller first. The old token should now get HTTP 401. Restart the corresponding Agent next. Verify a new snapshot is accepted, last contact advances in `portolan status sources` and the old token still receives 401. An unchanged snapshot may keep its version.

## Switching and rollback

For a manual or v0.5.0 installation in a pre-production environment, keep the same CLI, configuration format and state. The old `portolan.service` or `/usr/local/etc/rc.d/portolan` and its enable settings remain under local control. You can continue using that entry point with the new binary.

1. Before installation, inventory existing instances, enable settings, binary ownership and working directories. On Linux use `systemctl cat` and `systemctl is-enabled` for the old and both new names, including local overrides, masks and drop-ins. Check `dpkg -S` for the new unit paths. On FreeBSD inspect the scripts, `pkg which` and `sysrc -a | grep '^portolan.*_enable='`. Resolve any unmanaged name collisions, other package ownership or pre-enabled new roles first. Save the original files and settings.
2. Pause source and configuration changes. While the old Controller is still running, use the [management environment](configuration.md) to run `portolan status sources` and `portolan plan`. Resolve pending or unexpected writes before proceeding. **The Controller reconciles immediately on startup.** Isolate publication targets first if zero writes are required. A check after startup is too late to prevent dispatch.
3. Record the old working directory with `readlink /proc/PID/cwd` on Linux or `procstat -f PID` (cwd) on FreeBSD. Resolve every relative database, file source, certificate and key path against that directory. For example, with cwd `/srv/old` and `"database":"state/controller.db"`, check `cd /srv/old && realpath state/controller.db` and use `/srv/old/state/controller.db` in the new JSON. Check `test -f` and `test -s` on the original file and verify access as above. **Pause if an existing database is missing, empty or inaccessible.** Only fresh deployments may create an empty store.
4. Stop the old Agents and Controller. Keep the old package or executable, scripts, configuration, credentials, keys and a stopped copy of each database. Move conflicting unmanaged executables aside and install the selected package as above. To switch, disable the old entry point first (for example `systemctl disable portolan.service` or `sysrc portolan_enable=NO` if that was its switch). Check paths and permissions again.
5. Check `portolan version`, start the Controller then the Agents as needed. Verify service status, one instance per intended role and the expected UIDs with `ps -ax -o uid,pid,command | grep '[p]ortolan'`. Check sources and plan again before enabling at boot.
6. To roll back or uninstall, stop and disable each adopted role, e.g. `systemctl disable --now portolan-agent` or `service portolan_agent onestop` and `sysrc portolan_agent_enable=NO`. Remove the package with `apt remove portolan` or `pkg delete portolan`. Run `systemctl daemon-reload` on Linux. User files remain. For rollback reinstall the previous package or restore the manual binary, configuration and original service settings. Compare current state with the backup before deciding whether to restore a stopped database. Preserve any newer state. Restart the original services and recheck status and plan.

## Check the version

`portolan version` needs no configuration, credentials, database or network. The example release prints `portolan v0.5.1`. A build without an injected tag prints `portolan dev`, including builds from the independent container workflow.
