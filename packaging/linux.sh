#!/bin/sh
# Run from the repository root. Only use --install-test on a disposable runner.
set -eu

tag=${1:?expected vX.Y.Z}
printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'
version=${tag#v}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p dist
printf 'portolan %s\n' "$tag" > "$work/expected"
native=$(dpkg --print-architecture)

for arch in amd64 arm64; do
    root="$work/$arch"
    bin="$root/usr/bin"
    deb="dist/portolan_${version}_$arch.deb"
    archive="dist/portolan_${version}_linux_$arch.tar.gz"
    units=/usr/lib/systemd/system
    mkdir -p "$bin" "$root/DEBIAN" "$root$units"
    for role in controller agent; do
        install -m 0644 "packaging/systemd/portolan-$role.service" "$root$units/"
    done
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -mod=readonly -trimpath \
        -ldflags "-X main.version=$tag" -o "$bin/portolan" ./cmd/portolan
    cat > "$root/DEBIAN/control" <<CONTROL
Package: portolan
Version: $version
Architecture: $arch
Maintainer: Portolan <c1emon@users.noreply.github.com>
Homepage: https://github.com/c1emon/portolan
Description: Publish service hostnames to ingress and DNS targets
CONTROL
    dpkg-deb --root-owner-group --build "$root" "$deb"
    test "$(dpkg-deb -f "$deb" Package)" = portolan
    test "$(dpkg-deb -f "$deb" Version)" = "$version"
    test "$(dpkg-deb -f "$deb" Architecture)" = "$arch"
    unpacked="$work/deb-$arch"
    dpkg-deb -x "$deb" "$unpacked"
    cat > "$work/files" <<FILES
f 755 /usr/bin/portolan
f 644 $units/portolan-agent.service
f 644 $units/portolan-controller.service
FILES
    find "$unpacked" ! -type d -printf '%y %m /%P\n' | LC_ALL=C sort -k3 > "$work/actual-files"
    cmp "$work/files" "$work/actual-files"
    case "$arch" in
        amd64) machine='Advanced Micro Devices X86-64' ;;
        arm64) machine='AArch64' ;;
    esac
    LC_ALL=C readelf -h "$unpacked/usr/bin/portolan" | grep -Eq "Machine:[[:space:]]+$machine$"

    tar -czf "$archive" -C "$bin" portolan
    test "$(tar -tzf "$archive")" = portolan
    manual="$work/tar-$arch"
    mkdir "$manual"
    tar -xzf "$archive" -C "$manual"
    test -x "$manual/portolan"
    cmp "$manual/portolan" "$unpacked/usr/bin/portolan"

    if [ "${2:-}" = --install-test ] && [ "$arch" = "$native" ]; then
        (cd "$manual" && ./portolan version) > "$work/actual"
        cmp "$work/expected" "$work/actual"
        sudo apt-get install -y "./$deb"
        test "$(dpkg-query -W -f='${Version} ${Architecture}' portolan)" = "$version $arch"
        /usr/bin/portolan version > "$work/actual"
        cmp "$work/expected" "$work/actual"
        systemd-analyze verify "$units/portolan-controller.service" "$units/portolan-agent.service"
        for role in controller agent; do
            test "$(systemctl is-enabled "portolan-$role.service")" = disabled
            test "$(systemctl is-active "portolan-$role.service")" = inactive
        done
    fi
done
