#!/bin/bash

# The vendor cloud images accept a NoCloud seed and an ephemeral SSH key.
boot_cloud_vm() {
    local url checksum algorithm disk_growth machine cpu emulator accel deadline cpus username
    local emulator_url emulator_sha256
    local -a firmware

    url=$(jq -er '.image.url' <<< "$PTY_GUEST")
    checksum=$(jq -er '.image.checksum.digest' <<< "$PTY_GUEST")
    algorithm=$(jq -er '.image.checksum.algorithm' <<< "$PTY_GUEST")
    disk_growth=$(jq -r '.disk_growth // empty' <<< "$PTY_GUEST")
    curl -fsSL --retry 3 "$url" -o "$work/disk.qcow2"
    case "$algorithm" in
        sha256|sha512) printf '%s  %s\n' "$checksum" "$work/disk.qcow2" | "${algorithm}sum" -c - ;;
        *) echo "Unexpected image checksum algorithm: $algorithm" >&2; return 1 ;;
    esac
    if [[ -n $disk_growth ]]; then
        qemu-img resize "$work/disk.qcow2" "$disk_growth"
    fi
    ssh-keygen -q -t ed25519 -N '' -f "$work/identity"
    if [[ $GUEST_SYSTEM == alpine ]]; then
        username=alpine
        cat > "$work/user-data" <<CONFIG
#cloud-config
ssh_pwauth: false
ssh_authorized_keys:
  - $(cat "$work/identity.pub")
CONFIG
    else
        username=ptyci
        cat > "$work/user-data" <<CONFIG
#cloud-config
users:
  - name: ptyci
    lock_passwd: true
    ssh_authorized_keys:
      - $(cat "$work/identity.pub")
CONFIG
    fi
    printf 'instance-id: pty-ci\nlocal-hostname: pty-ci\n' > "$work/meta-data"
    cloud-localds "$work/seed.img" "$work/user-data" "$work/meta-data"

    accel=tcg
    cpu=max
    if [[ -r /dev/kvm && -w /dev/kvm ]]; then
        accel=kvm
        cpu=host
    fi
    cpus=4
    case "$TARGET_ARCH" in
        arm64)
            machine=virt
            firmware=(-bios /usr/share/qemu-efi-aarch64/QEMU_EFI.fd)
            emulator=qemu-system-aarch64
            ;;
        amd64)
            machine=q35
            cp /usr/share/OVMF/OVMF_VARS_4M.fd "$work/OVMF_VARS.fd"
            firmware=(-drive if=pflash,format=raw,unit=0,readonly=on,file=/usr/share/OVMF/OVMF_CODE_4M.fd
                -drive "if=pflash,format=raw,unit=1,file=$work/OVMF_VARS.fd")
            emulator=qemu-system-x86_64
            ;;
        ppc64le)
            # AnyVM limits POWER TCG guests to one vCPU. The PTY suite needs two.
            emulator_url=$(jq -er '.emulator.url' <<< "$PTY_GUEST")
            emulator_sha256=$(jq -er '.emulator.sha256' <<< "$PTY_GUEST")
            curl -fsSL --retry 3 "$emulator_url" -o "$work/qemu.tar.zst"
            printf '%s  %s\n' "$emulator_sha256" "$work/qemu.tar.zst" | sha256sum -c -
            tar --zstd -xf "$work/qemu.tar.zst" -C "$work"
            machine=pseries,cap-cfpc=broken,cap-sbbc=broken,cap-ibs=broken,cap-ccf-assist=off
            accel=tcg
            cpu=power9
            cpus=2
            firmware=()
            emulator="$work/qemu10-ppc64le/bin/qemu-system-ppc64"
            ;;
    esac

    "$emulator" -machine "$machine,accel=$accel" -cpu "$cpu" -smp "$cpus" -m 4096 \
        "${firmware[@]}" -display none -serial "file:$work/cloud-serial.log" -monitor none \
        -drive "if=virtio,format=qcow2,file=$work/disk.qcow2" \
        -drive "if=virtio,format=raw,readonly=on,file=$work/seed.img" \
        -nic user,model=virtio-net-pci,hostfwd=tcp:127.0.0.1:2222-:22 &
    qemu_pid=$!
    guest=(-i "$work/identity" -p 2222 -o IdentitiesOnly=yes -o ConnectTimeout=5
        -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile="$work/known_hosts" "$username@127.0.0.1")
    deadline=$((SECONDS + 480))
    until ssh -T -o BatchMode=yes "${guest[@]}" true 2>"$work/ssh.log"; do
        if ! kill -0 "$qemu_pid" 2>/dev/null || ((SECONDS >= deadline)); then
            echo "The $GUEST_SYSTEM VM did not reach SSH." >&2
            cat "$work/ssh.log" >&2
            return 1
        fi
        sleep 5
    done
}
