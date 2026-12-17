#!/bin/bash
set -euo pipefail

guest_id=$(jq -er '.id' <<< "$PTY_GUEST")
guest_name=$(jq -er '.name' <<< "$PTY_GUEST")
guest_os=$(jq -er '.os' <<< "$PTY_GUEST")
guest_arch=$(jq -er '.arch' <<< "$PTY_GUEST")
guest_release=$(jq -er '.release' <<< "$PTY_GUEST")
image=$(jq -er '.image.ref | select(test("@sha256:[0-9a-f]{64}$"))' <<< "$PTY_GUEST")

echo "Resolved Go version: $GO_VERSION"
work=$(mktemp -d)
cleanup() {
    docker logs "$guest_id" 2>&1 || true
    docker rm -f "$guest_id" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$work/oem/source" "$work/shared" "$work/storage"
git archive HEAD | tar -xf - -C "$work/oem/source"
cp .github/scripts/check-server-2019.ps1 "$work/oem/"
jq --arg go_version "$GO_VERSION" '. + {go_version: $go_version}' <<< "$PTY_GUEST" > "$work/oem/guest.json"
python3 .github/scripts/download-go.py "$GO_VERSION" "$guest_os" "$guest_arch" "$work/go.zip"
unzip -q "$work/go.zip" -d "$work/oem"
rm "$work/go.zip"
cat > "$work/oem/install.bat" <<'BAT'
@echo off
powershell.exe -NoProfile -Command "Set-SmbClientConfiguration -EnableInsecureGuestLogons $true -Force"
powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\OEM\check-server-2019.ps1 > C:\OEM\test.log 2>&1
set "TEST_STATUS=%ERRORLEVEL%"
copy /y C:\OEM\test.log \\host.lan\Data\test.log || exit /b 1
>\\host.lan\Data\status.tmp echo %TEST_STATUS%
if errorlevel 1 exit /b 1
ren \\host.lan\Data\status.tmp status.txt
BAT
sed -i 's/$/\r/' "$work/oem/install.bat"
chmod 777 "$work/shared"

accel=(--env KVM=N)
if [[ -c /dev/kvm ]]; then
    accel=(--device /dev/kvm)
fi
docker run --detach --name "$guest_id" \
    "${accel[@]}" --device /dev/net/tun --cap-add NET_ADMIN \
    --env "VERSION=$guest_release" --env CPU_CORES=4 --env RAM_SIZE=6G --env DISK_SIZE=40G \
    --mount "type=bind,src=$work/oem,dst=/oem,readonly" \
    --mount "type=bind,src=$work/shared,dst=/shared" \
    --mount "type=bind,src=$work/storage,dst=/storage" \
    "$image"

deadline=$((SECONDS + 1800))
until [[ -f $work/shared/status.txt ]]; do
    if [[ $(docker inspect --format '{{.State.Running}}' "$guest_id") != true ]] ||
        ((SECONDS >= deadline)); then
        echo "$guest_name did not return a test result." >&2
        exit 1
    fi
    sleep 10
done
cat "$work/shared/test.log"
[[ $(tr -d '\r\n ' < "$work/shared/status.txt") == 0 ]]
