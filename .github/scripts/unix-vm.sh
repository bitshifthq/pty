#!/bin/bash
set -euo pipefail

backend=$(jq -er '.backend' <<< "$PTY_GUEST")
TARGET_OS=$(jq -er '.os' <<< "$PTY_GUEST")
TARGET_ARCH=$(jq -er '.arch' <<< "$PTY_GUEST")
GUEST_SYSTEM=$(jq -er '.system' <<< "$PTY_GUEST")
GUEST_RELEASE=$(jq -er '.release' <<< "$PTY_GUEST")
GUEST_BUILD=$(jq -r '.build // empty' <<< "$PTY_GUEST")

# These values are passed as single-quoted arguments to the guest login shell.
for value in "$GO_VERSION" "$TARGET_OS" "$TARGET_ARCH" "$GUEST_SYSTEM" "$GUEST_RELEASE" "$GUEST_BUILD"; do
    if [[ $value == *[!a-zA-Z0-9._-]* ]]; then
        echo "Invalid guest argument: $value" >&2
        exit 1
    fi
done

echo "Resolved Go version: $GO_VERSION"
work=$(mktemp -d)
qemu_pid=
cleanup() {
    local status=$?
    if ((status != 0)); then
        find "$work" -name '*serial*.log' -exec tail -n 80 {} \;
    fi
    if [[ -n $qemu_pid ]]; then kill "$qemu_pid" 2>/dev/null || true; fi
    rm -rf "$work"
}
trap cleanup EXIT

# Share only committed source and the verified guest toolchain.
mkdir -p "$work/bundle/source"
git archive HEAD | tar -xf - -C "$work/bundle/source"
printf '%s\n' "$RUNTIME_CHECKS" > "$work/bundle/source/.github/scripts/check-runtime.sh"
python3 .github/scripts/download-go.py "$GO_VERSION" "$TARGET_OS" "$TARGET_ARCH" "$work/bundle/go.tar.gz"
if [[ $TARGET_OS == solaris || $TARGET_OS == illumos ]]; then
    # The base system tar cannot read the Go distribution's PAX headers.
    tar -xzf "$work/bundle/go.tar.gz" -C "$work"
    tar --format=ustar -czf "$work/bundle/go.tar.gz" -C "$work" go
    rm -rf "$work/go"
fi

sudo apt-get update -qq
packages=(qemu-utils ipxe-qemu)
case "$TARGET_ARCH" in
    amd64) packages+=(qemu-system-x86 ovmf) ;;
    arm64) packages+=(qemu-system-arm qemu-efi-aarch64) ;;
    ppc64le) packages+=(qemu-system-ppc) ;;
    s390x) packages+=(qemu-system-s390x) ;;
    loong64)
        packages+=(build-essential bzip2 libfdt-dev libglib2.0-dev libpixman-1-dev
            libslirp-dev ninja-build pkg-config python3-pip python3-setuptools python3-venv python3-wheel)
        ;;
esac
if [[ $backend == qemu ]]; then packages+=(cloud-image-utils); fi
sudo apt-get install --no-install-recommends -y -qq "${packages[@]}"
if [[ -c /dev/kvm ]]; then sudo setfacl -m "u:$USER:rw" /dev/kvm; fi

if [[ $TARGET_ARCH == loong64 ]]; then
    # The AnyVM fallback predates the floating-point branch fix in QEMU #4209.
    emulator_url=$(jq -er '.emulator.url' <<< "$PTY_GUEST")
    emulator_sha256=$(jq -er '.emulator.sha256' <<< "$PTY_GUEST")
    curl -fsSL --retry 3 "$emulator_url" -o "$work/qemu.tar.xz"
    printf '%s  %s\n' "$emulator_sha256" "$work/qemu.tar.xz" | sha256sum -c -
    mkdir "$work/qemu-source" "$work/qemu-build"
    tar -xJf "$work/qemu.tar.xz" --strip-components=1 -C "$work/qemu-source"
    (
        cd "$work/qemu-build"
        "$work/qemu-source/configure" --prefix="$work/qemu" --target-list=loongarch64-softmmu \
            --python=/usr/bin/python3 --disable-docs --disable-download --enable-slirp
        make -j "$(nproc)" install
    )
    rm -rf "$work/qemu-source" "$work/qemu-build" "$work/qemu.tar.xz"
    test -s "$work/qemu/share/qemu/edk2-loongarch64-code.fd"
    export PATH="$work/qemu/bin:$PATH"
    qemu-system-loongarch64 --version
fi

case "$backend" in
    qemu)
        source .github/scripts/cloud-vm.sh
        boot_cloud_vm
        ;;
    anyvm)
        launcher_url=$(jq -er '.anyvm_launcher.url' .github/pty-guests.json)
        launcher_sha256=$(jq -er '.anyvm_launcher.sha256' .github/pty-guests.json)
        guest_cpu=$(jq -er '.cpu' <<< "$PTY_GUEST")
        guest_builder=$(jq -er '.builder' <<< "$PTY_GUEST")
        curl -fsSL --retry 3 "$launcher_url" -o "$work/anyvm.py"
        printf '%s  %s\n' "$launcher_sha256" "$work/anyvm.py" | sha256sum -c -
        python3 "$work/anyvm.py" --os "$GUEST_SYSTEM" --release "$GUEST_RELEASE" \
            --arch "$guest_cpu" --builder "$guest_builder" --mem 4096 --cpu 4 \
            --data-dir "$work/vm" --detach --ssh-name pty-guest --serial off \
            --loopback-only --remote-vnc no --vnc off --status-file "$work/status.json"
        qemu_pid=$(jq -er '.qemu_pid' "$work/status.json")
        if [[ $TARGET_ARCH == loong64 && $(readlink -f "/proc/$qemu_pid/exe") != "$work/qemu/bin/qemu-system-loongarch64" ]]; then
            echo 'AnyVM did not launch the pinned LoongArch QEMU.' >&2
            exit 1
        fi
        guest=(pty-guest)
        ;;
    *) echo "Unexpected Unix guest backend: $backend" >&2; exit 1 ;;
esac

# Some BSD images use csh as the login shell.
command='set -eu; dir=$(mktemp -d "$HOME/pty-ci.XXXXXXXXXX"); '
command+='trap "cd /; rm -rf \"$dir\"" 0; cd "$dir"; '
command+='TMPDIR="$dir/tmp"; export TMPDIR; mkdir "$TMPDIR"; tar -xf -; '
command+='sh ./source/.github/scripts/check-unix-guest.sh "$@"'
tar --format=ustar -cf - -C "$work/bundle" . |
    ssh -T -o BatchMode=yes "${guest[@]}" \
        "sh -c '$command' sh '$GO_VERSION' '$TARGET_OS' '$TARGET_ARCH' '$GUEST_SYSTEM' '$GUEST_RELEASE' '$GUEST_BUILD'"
