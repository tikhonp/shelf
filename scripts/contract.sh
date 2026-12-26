#!/bin/sh
# Runs the Navidrome contract tests in Linux containers sharing a Docker volume.
set -eu
name=shelf-contract-$$
work=$(mktemp -d)
clean() { docker rm -f "$name-nd" >/dev/null 2>&1 || true; docker volume rm "$name" >/dev/null 2>&1 || true; }
trap 'clean; rm -rf "$work"' EXIT
arch=$(docker version -f '{{.Server.Arch}}')
GOOS=linux GOARCH=$arch CGO_ENABLED=0 go test -c -tags contract -o "$work/library.test" ./internal/modules/library
run_contract() {
	img=$1 test=$2 import=$3
	echo "Testing $img ($test, auto-import $import)"
	docker volume create "$name" >/dev/null
	set -- -d --name "$name-nd" -v "$name:/music:ro" -e ND_SCANNER_SCHEDULE=0 -e ND_SCANNER_WATCHERWAIT=0 -e ND_LOGLEVEL=error
	[ "$import" = default ] || set -- "$@" -e "ND_AUTOIMPORTPLAYLISTS=$import"
	docker run "$@" "$img" >/dev/null
	status=0
	docker run --rm --network "container:$name-nd" -v "$name:/music" -v "$work:/t:ro" -v "$PWD/internal/modules/library:/src:ro" -w /src \
		-e SHELF_CONTRACT_NAVIDROME=http://127.0.0.1:4533 -e SHELF_CONTRACT_MUSIC=/music -e "SHELF_CONTRACT_IMPORT=$import" \
		alpine:3.25 sh -ec '[ "$1" != TestNavidromeContract ] || apk add --no-cache -q ffmpeg; exec /t/library.test -test.run "^$1$" -test.v -test.count=1' sh "$test" || status=$?
	[ "$status" -eq 0 ] || { docker logs --tail 50 "$name-nd"; exit "$status"; }
	clean
}
run_contract "${SHELF_CONTRACT_IMAGE:-deluan/navidrome:latest}" TestNavidromeContract default
for v in 0.64.2 0.66.0; do
	for e in true false; do
		run_contract "deluan/navidrome:$v" TestPlaylistContract "$e"
	done
done
