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
controller=/usr/local/etc/rc.d/portolan_controller
agent=/usr/local/etc/rc.d/portolan_agent
mkdir -p "$work/root/usr/local/etc/rc.d"
for role in controller agent; do
    account=portolan
    if [ "$role" = agent ]; then account=portolan-agent; fi
    script="$work/root/usr/local/etc/rc.d/portolan_$role"
    sed -e "s/@ROLE@/$role/g" -e "s/@ACCOUNT@/$account/g" packaging/portolan.rc.in > "$script"
    sh -n "$script"
    chmod 0755 "$script"
done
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
files: {
    "$binary": "$(sha256 -q "$work/root$binary")",
    "$controller": "$(sha256 -q "$work/root$controller")",
    "$agent": "$(sha256 -q "$work/root$agent")"
}
MANIFEST

pkg create -M "$work/manifest" -r "$work/root" -o "$work"
package="dist/portolan-$version-freebsd15-amd64.pkg"
mv "$work/portolan-$version.pkg" "$package"
test "$(pkg query -F "$package" '%n %v %q')" = "portolan $version FreeBSD:15:amd64"
printf '%s\n' "$binary" "$agent" "$controller" > "$work/files"
pkg query -F "$package" '%Fp' | LC_ALL=C sort > "$work/actual-files"
cmp "$work/files" "$work/actual-files"
mkdir "$work/unpacked"
tar -xf "$package" -C "$work/unpacked"
for path in "$binary" "$controller" "$agent"; do
    test "$(stat -f '%HT %Lp' "$work/unpacked$path")" = 'Regular File 755'
    cmp "$work/root$path" "$work/unpacked$path"
done

if [ "${2:-}" = --install-test ]; then
    pkg add "$package"
    test "$(pkg query '%v' portolan)" = "$version"
    printf 'portolan %s\n' "$tag" > "$work/expected"
    "$binary" version > "$work/actual"
    cmp "$work/expected" "$work/actual"
    for service in portolan_controller portolan_agent; do
        service "$service" rcvar | grep -q "^${service}_enable=.*NO"
        if service "$service" onestatus; then exit 1; fi
    done
    sh packaging/freebsd-service-test.sh
fi
