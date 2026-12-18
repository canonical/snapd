#!/bin/bash

tree_name() {
    basename "$NESTED_FAKESTORE_BLOB_DIR/dm-verity/${1}_${2}_"*.dmverity
}

check_seed_tree() {
    local tree
    tree=$(tree_name "$1" "$2")
    remote.exec "sudo cmp /run/mnt/ubuntu-seed/snaps/$tree /var/lib/snapd/snaps/$tree"
}

check_verity_mount() {
    local name=$1 rev=$2 tree digest device
    tree=$(tree_name "$name" "$rev")
    digest=${tree#"${name}_${rev}_"}
    digest=${digest%.dmverity}
    remote.exec "snap list $name" | MATCH "^$name +[^ ]+ +$rev +"
    device=$(remote.exec "findmnt -nro MAJ:MIN -M /snap/$name/$rev")
    remote.exec "cat /sys/dev/block/$device/dm/name" | MATCH "^${digest}-verity$"
}

check_loop_mount() {
    remote.exec "snap list $1" | MATCH "^$1 +[^ ]+ +1 +"
    remote.exec "findmnt -nro SOURCE -M /snap/$1/1" | MATCH '^/dev/loop[0-9]+$'
}

check_system() {
    check_verity_mount core26 "$1"
    check_verity_mount pc "$1"
    check_verity_mount "$VERITY_APP" 1
    # These snaps still use plain loop mounts despite having hash trees.
    check_loop_mount pc-kernel
    check_loop_mount snapd
}

check_remodelled_system() {
    check_system 2
    check_verity_mount "$STORE_APP" 1
}

wait_for_reboot_change() {
    remote.wait-for reboot "$1"
    remote.wait-for snap-command
    remote.exec "sudo snap watch $2"
    remote.exec 'sudo cat /var/lib/snapd/modeenv' | MATCH '^mode=run$'
}

reboot_into() {
    local mode=$1 boot_id
    boot_id=$(tests.nested boot-id)
    if [ "$mode" = run ]; then
        remote.exec 'sudo reboot' || true
    else
        remote.exec "sudo snap reboot --$mode $2"
    fi
    remote.wait-for reboot "$boot_id"
    remote.wait-for snap-command
    remote.exec 'sudo snap wait system seed.loaded'
    if [ "$mode" = factory-reset ]; then
        mode=run
    fi
    remote.exec 'sudo cat /var/lib/snapd/modeenv' | MATCH "^mode=$mode$"
}
