#!/bin/sh
# Run from the repository root. Only use --install-test in a disposable VM.
set -eu

tag=${1:?expected vX.Y.Z}
printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'
version=${tag#v}
case "$(freebsd-version -u)" in
    15.1-RELEASE*) ;;
    *) echo "FreeBSD 15.1-RELEASE required" >&2; exit 1 ;;
esac
test "$(uname -m)" = amd64

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p dist "$work/root/usr/local/bin"
binary=/usr/local/bin/portolan
CGO_ENABLED=0 go build -mod=readonly -trimpath \
    -ldflags "-X main.version=$tag" -o "$work/root$binary" ./cmd/portolan
cat > "$work/manifest" <<MANIFEST
name: "portolan"
version: "$version"
origin: "net/portolan"
comment: "Publish service hostnames to ingress and DNS targets"
desc: "Portolan Controller, Agent and management CLI."
maintainer: "c1emon@users.noreply.github.com"
www: "https://github.com/c1emon/portolan"
prefix: "/usr/local"
files: { "$binary": "$(sha256 -q "$work/root$binary")" }
MANIFEST

pkg create -M "$work/manifest" -r "$work/root" -o "$work"
package="dist/portolan-$version-freebsd15-amd64.pkg"
mv "$work/portolan-$version.pkg" "$package"
test "$(pkg query -F "$package" '%n %v %q')" = "portolan $version FreeBSD:15:amd64"
test "$(pkg query -F "$package" '%Fp')" = "$binary"

if [ "${2:-}" = --install-test ]; then
    pkg add "$package"
    test "$(pkg query '%v' portolan)" = "$version"
    printf 'portolan %s\n' "$tag" > "$work/expected"
    "$binary" version > "$work/actual"
    cmp "$work/expected" "$work/actual"
fi
