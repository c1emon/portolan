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
    mkdir -p "$bin" "$root/DEBIAN"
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
    test "$(find "$unpacked" ! -type d)" = "$unpacked/usr/bin/portolan"
    test -x "$unpacked/usr/bin/portolan"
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
    fi
done
