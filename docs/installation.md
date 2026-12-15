# Installing Portolan

Choose one artifact from the [GitHub Release](https://github.com/c1emon/portolan/releases) and download its `SHA256SUMS` into the same empty directory. The examples use tag `v0.5.0`. Substitute the version and architecture you selected.

| Platform | Artifact | Executable |
| --- | --- | --- |
| Debian or Ubuntu, amd64 or arm64 | `portolan_0.5.0_amd64.deb` or `portolan_0.5.0_arm64.deb` | `/usr/bin/portolan` |
| Linux, amd64 or arm64 | `portolan_0.5.0_linux_amd64.tar.gz` or `portolan_0.5.0_linux_arm64.tar.gz` | `./portolan` after extraction |
| FreeBSD 15.1 amd64 | `portolan-0.5.0-freebsd15-amd64.pkg` | `/usr/local/bin/portolan` |

Check `command -v portolan` and inspect the destination before installation. A manually copied executable can be overwritten or shadow a package in your PATH. Check file ownership with `dpkg -S /usr/bin/portolan` or `pkg which /usr/local/bin/portolan`. Back up unmanaged binaries before replacing them. Use the owning package manager for managed files.

The packages install only the executable. You manage service definitions, configuration, environment, databases and restarts. Before upgrading, stop the services, back up configuration and databases, and review [migration and rollback](publisher-contract.md#协同升级与退役) and the [listener rules](configuration.md#controller-listeners). Restart the Controller before the Agents.

## Debian and Ubuntu

Match the package to `dpkg --print-architecture`. Verify that the chosen file reports `OK` before continuing. Run the installation command as root.

```sh
sha256sum --check --ignore-missing SHA256SUMS
apt install ./portolan_0.5.0_amd64.deb
/usr/bin/portolan version
```

## Linux manual deployment

Choose amd64 for x86_64 or arm64 for aarch64. Verify the archive, extract it into a new directory and run it directly. The archive contains the same executable as the matching Debian package.

```sh
sha256sum --check --ignore-missing SHA256SUMS &&
  mkdir portolan-0.5.0 &&
  tar -xzf portolan_0.5.0_linux_amd64.tar.gz -C portolan-0.5.0 &&
  cd portolan-0.5.0 &&
  ./portolan version
```

Keep this directory or copy the executable to an unmanaged location. Point your service at the chosen absolute path. Keep the old binary and compatible configuration and state available for rollback.

## FreeBSD

The v0.5.0 build targets FreeBSD 15.1 amd64, ABI `FreeBSD:15:amd64`, using OPNsense CE 26.7.11 as its baseline. Check the release notes for the target of later versions. A successful FreeBSD installation test covers that FreeBSD environment only. OPNsense appliance compatibility requires separate testing. The package supplies no OPNsense plugin or package repository.

Compare the printed digest with the matching entry in `SHA256SUMS` before running `pkg add` as root.

```sh
sha256 -q portolan-0.5.0-freebsd15-amd64.pkg
pkg add ./portolan-0.5.0-freebsd15-amd64.pkg
/usr/local/bin/portolan version
```

## Check the version

`portolan version` needs no configuration, credentials, database or network. The example release prints `portolan v0.5.0`. A build without an injected tag prints `portolan dev`, including builds from the independent container workflow.
