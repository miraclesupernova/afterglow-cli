#!/usr/bin/env bash
# Builds the afterglow CLI for every platform the GitHub Action runs on: one
# archive per OS and architecture, plus SHA256SUMS.
#
#   dist.sh VERSION OUTDIR [GOOS/GOARCH ...]
#
# Archives are named afterglow_<version>_<os>_<arch>.tar.gz (.zip on
# Windows), each holding the one binary. The build uses no cgo, so each
# binary runs without any system libraries. Builds are reproducible: the
# same commit and Go version give the same programs on any machine. The
# archives carry the commit's time and no owner, but macOS and Linux write tar
# headers differently, so compare the programs, not a .tar.gz's checksum.
#
# The Windows programs get their signatures from signatures/VERSION, when the
# checkout has them (winsig.py attaches them). With REQUIRE_SIGNATURES=1 a
# release version without them stops the build; a pre-release may go unsigned.
set -euo pipefail
export TZ=UTC # touch and zip write local times

name=$(basename "$0")
version=${1:?usage: $name VERSION OUTDIR [GOOS/GOARCH ...]}
out=${2:?usage: $name VERSION OUTDIR [GOOS/GOARCH ...]}
shift 2
targets=("$@")
if [ ${#targets[@]} -eq 0 ]; then
	targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64)
fi
if ! [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
	echo "$name: $version is not a version like 1.2.3" >&2
	exit 2
fi

root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
rm -f "$out"/afterglow_"${version}"_* "$out/SHA256SUMS"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The archives use the commit's timestamp, so they change only when the source does.
stamp=$(git -C "$root" log -1 --format=%ct 2>/dev/null || echo 0)
touch_stamp=$(date -u -r "$stamp" +%Y%m%d%H%M.%S 2>/dev/null || date -u -d "@$stamp" +%Y%m%d%H%M.%S)

sum() {
	if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

# targz writes FILE from DIR into ARCHIVE, owned by uid 0 with no user or group name.
targz() {
	if tar --version 2>/dev/null | grep -q GNU; then
		tar -C "$3" --owner=0 --group=0 --numeric-owner --mtime="@$stamp" -cf - "$1"
	else
		tar -C "$3" --uid 0 --gid 0 --uname '' --gname '' -cf - "$1"
	fi | gzip -n -9 >"$2"
}

for target in "${targets[@]}"; do
	goos=${target%/*}
	goarch=${target#*/}
	exe=afterglow
	[ "$goos" = windows ] && exe=afterglow.exe
	dir="$work/$goos-$goarch"
	mkdir -p "$dir"
	(cd "$root" && CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -buildvcs=false \
		-ldflags "-s -w -X main.version=$version" -o "$dir/$exe" ./cmd/afterglow)
	if [ "$goos" = windows ]; then
		signature="$root/signatures/$version/windows_$goarch.sig"
		if [ -f "$signature" ]; then
			"$root/scripts/winsig.py" attach "$dir/$exe" "$signature"
		elif [ -n "${REQUIRE_SIGNATURES:-}" ] && [[ $version != *-* ]]; then
			echo "$name: no signature for windows/$goarch $version" >&2
			exit 1
		fi
	fi
	touch -t "$touch_stamp" "$dir/$exe"
	archive="afterglow_${version}_${goos}_${goarch}"
	if [ "$goos" = windows ]; then
		(cd "$dir" && zip -q -X "$out/$archive.zip" "$exe")
	else
		targz "$exe" "$out/$archive.tar.gz" "$dir"
	fi
done

(cd "$out" && sum afterglow_"${version}"_* >SHA256SUMS)
echo "$name: $(wc -l <"$out/SHA256SUMS" | tr -d ' ') archives in $out"
