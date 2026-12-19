#!/bin/bash

# Guest setup helpers for SSH users, proxy and NTP configuration, and test tools.

nested_prepare_ssh() {
    if nested_is_core_ge 24; then
        remote.exec "sudo useradd --uid 12345 --create-home --extrausers test"
        remote.exec "sudo useradd --create-home --extrausers external"
    else 
        remote.exec "sudo adduser --uid 12345 --extrausers --quiet --disabled-password --gecos '' test"
        remote.exec "sudo adduser --extrausers --quiet --disabled-password --gecos '' external"
    fi
    
    remote.exec "echo test:ubuntu123 | sudo chpasswd"
    remote.exec "echo 'test ALL=(ALL) NOPASSWD:ALL' | sudo tee /etc/sudoers.d/create-user-test"
    # Check we can connect with the new test user and make sudo
    remote.exec --user test --pass ubuntu123 "sudo true"

    remote.exec "echo external:ubuntu123 | sudo chpasswd"
    remote.exec "echo 'external ALL=(ALL) NOPASSWD:ALL' | sudo tee /etc/sudoers.d/create-user-external"
    # Check we can connect with the new external user and make sudo
    remote.exec --user external --pass ubuntu123 "sudo true"

    # Kill the test and external users' sessions to ensure a clean state
    remote.exec "sudo loginctl kill-user test"
    remote.exec "sudo loginctl kill-user external"
}


# Configure the egress proxy for the nested VM as a whole.
nested_setup_vm_proxy_env() {
    echo "Configuring proxy on the nested VM"
    nested_no_proxy="${NO_PROXY},10.0.2.2"

    # Ensure the nameservers used are the same than the host vm
    if os.query is-ubuntu-ge 18.04; then
        net_interface="$(ip route show default | awk '{print $5}')"
        nameservers="$(resolvectl status "$net_interface" | grep "DNS Servers:" | cut -d: -f2)"
        if [ -n "$nameservers" ]; then
            remote.exec "grep -v '^nameserver' /etc/resolv.conf > /tmp/resolv.conf"
            for nameserver in $nameservers; do
                remote.exec "echo nameserver $nameserver >> /tmp/resolv.conf"
            done
            remote.exec "sudo cp /tmp/resolv.conf /etc/resolv.conf"
        fi
    else
        remote.push /etc/resolv.conf
        remote.exec "sudo cp resolv.conf /etc/resolv.conf"
        remote.exec "rm resolv.conf"
    fi

    # Add proxy configuration in /etc/environment
    remote.exec "echo HTTPS_PROXY=$HTTPS_PROXY | sudo tee -a /etc/environment"
    remote.exec "echo https_proxy=$HTTPS_PROXY | sudo tee -a /etc/environment"
    remote.exec "echo HTTP_PROXY=$HTTP_PROXY | sudo tee -a /etc/environment"
    remote.exec "echo http_proxy=$HTTP_PROXY | sudo tee -a /etc/environment"
    remote.exec "echo NO_PROXY=$nested_no_proxy | sudo tee -a /etc/environment"
    remote.exec "echo no_proxy=$nested_no_proxy | sudo tee -a /etc/environment"
    remote.exec "echo SNAPD_USE_PROXY=$SNAPD_USE_PROXY | sudo tee -a /etc/environment"
}

# Configure the snapd service in the nested VM with systemd drop-ins. The
# arguments say whether to use the egress proxy and pkgproxy, respectively.
nested_setup_vm_snapd_dropins() {
    local use_proxy="$1"
    local use_pkgproxy="$2"

    remote.retry -n 10 --wait 3 "systemctl is-enabled snapd"
    remote.exec "sudo systemctl stop snapd.service snapd.socket"
    remote.exec "sudo mkdir -p /etc/systemd/system/snapd.service.d"

    # Configure snapd to use the proxy
    if [ "$use_proxy" = 1 ]; then
        remote.exec "echo [Service] | sudo tee /etc/systemd/system/snapd.service.d/proxy.conf"
        remote.exec "echo Environment=HTTPS_PROXY=$HTTPS_PROXY HTTP_PROXY=$HTTP_PROXY https_proxy=$HTTPS_PROXY http_proxy=$HTTP_PROXY NO_PROXY=$nested_no_proxy no_proxy=$nested_no_proxy SNAPD_USE_PROXY=$SNAPD_USE_PROXY | sudo tee -a /etc/systemd/system/snapd.service.d/proxy.conf"
    fi

    # Configure snapd to use the pkgproxy. The 00- prefix makes this
    # drop-in sort first, so that any other drop-in setting
    # SNAPPY_FORCE_API_URL, such as the one for the fake store, wins.
    if [ "$use_pkgproxy" = 1 ]; then
        remote.exec "echo [Service] | sudo tee /etc/systemd/system/snapd.service.d/00-pkgproxy.conf"
        remote.exec "echo Environment=SNAPPY_FORCE_API_URL=$PKGPROXY_URL | sudo tee -a /etc/systemd/system/snapd.service.d/00-pkgproxy.conf"
        # Commands that talk to the store themselves, such as "snap download"
        # run with remote.exec, do not see the environment of snapd. Give them
        # pkgproxy as well. A command that sets another URL has its way.
        if ! remote.exec "grep -q ^SNAPPY_FORCE_API_URL= /etc/environment"; then
            remote.exec "echo SNAPPY_FORCE_API_URL=$PKGPROXY_URL | sudo tee -a /etc/environment"
        fi
    fi
    remote.exec "sudo systemctl daemon-reload"
    remote.exec "sudo systemctl start snapd.service snapd.socket"
    echo "snapd configuration added to the nested VM"
}

# Configure the NTP server in the nested VM. Sets the modified variable of the
# caller when the nested VM was changed.
nested_setup_vm_ntp() {
    echo "Configuring NTP server on the nested VM"
    # We reconfigure both chrony and timesyncd if installed. But
    # we only restart the one started.
    if remote.exec "[ -d /etc/chrony/sources.d ]"; then
        remote.exec "sudo rm /etc/chrony/sources.d/*.sources"
        echo "pool ${NTP_SERVER} iburst maxsources 1 nts prefer" | remote.exec "sudo tee /etc/chrony/sources.d/proxy.sources"
        # try-restart will not restart if not started. Important
        # if both timesyncd and chrony are installed but only one is
        # running
        remote.exec "sudo systemctl try-restart chrony.service"
        modified=1
    fi
    if remote.exec "[ -f /etc/systemd/timesyncd.conf ]"; then
        # Configure systemd-timesyncd to use the predefined ntp server
        CONF_FILE="/etc/systemd/timesyncd.conf"
        remote.exec "cp \"$CONF_FILE\" /tmp/timesyncd.conf"
        remote.exec "sed -i -e '/^NTP=/d' -e '/^FallbackNTP=/d' /tmp/timesyncd.conf"
        remote.exec "sed -i '/^\[Time\]/a NTP='\"$NTP_SERVER\" /tmp/timesyncd.conf"
        remote.exec "sed -i '/^\[Time\]/a FallbackNTP=' /tmp/timesyncd.conf"
        remote.exec "sudo cp /tmp/timesyncd.conf \"$CONF_FILE\""
        # try-restart will not restart if not started. Important
        # if both timesyncd and chrony are installed but only one is
        # running
        remote.exec "sudo systemctl try-restart systemd-timesyncd"
        modified=1
    fi
    echo "NTP server configuration added to the nested VM"
}

nested_setup_vm(){
    echo "Setting up the nested VM"
    local modified use_proxy use_pkgproxy
    modified=0

    use_proxy=0
    use_pkgproxy=0
    if [ "${SNAPD_USE_PROXY:-}" = true ]; then
        use_proxy=1
    fi
    if [ "${USE_PKGPROXY:-}" = true ] && [ -n "${PKGPROXY_URL:-}" ]; then
        use_pkgproxy=1
    fi

    if [ "$use_proxy" = 1 ]; then
        nested_setup_vm_proxy_env
    fi

    if [ "$use_proxy" = 1 ] || [ "$use_pkgproxy" = 1 ]; then
        nested_setup_vm_snapd_dropins "$use_proxy" "$use_pkgproxy"
        modified=1
    fi

    if [ -n "${NTP_SERVER:-}" ]; then
        nested_setup_vm_ntp
    fi

    if [ "${modified}" != 0 ]; then
        echo "Modifications have been made to the nested VM, syncing changes to disk"
        # Some modification have happened, before return back to a test
        # that might do a hard reset, we need to make sure the
        # modification are saved to disk.
        remote.exec "sudo sync"
        remote.exec --reconnect "true"
    fi
}

remote.exec_as() {
    local USER="$1"
    local PASSWD="$2"
    shift 2
    sshpass -p "$PASSWD" ssh -p "$NESTED_SSH_PORT" -o ConnectTimeout=10 -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no "$USER"@localhost "$@"
}

nested_create_tools_archive() {
    local archive_path="$NESTED_ASSETS_DIR/test-tools.tar"
    if [ -f "$archive_path" ]; then
        echo "$archive_path"
        return
    fi

    local staging_dir
    staging_dir="$(mktemp -d)"
    cp "$TESTSTOOLS/retry" "$TESTSTOOLS/not" "$staging_dir"

    # shellcheck source=tests/lib/spread-funcs.sh
    . "$TESTSLIB"/spread-funcs.sh
    local tool
    for tool in MATCH NOMATCH; do
        {
            echo '#!/bin/bash'
            type "$tool" | tail -n +2
            echo "$tool \"\$@\""
        } > "$staging_dir/$tool"
        chmod +x "$staging_dir/$tool"
    done

    mkdir -p "$NESTED_ASSETS_DIR"
    tar -C "$staging_dir" -cf "$archive_path" .
    rm -rf "$staging_dir"
    echo "$archive_path"
}

nested_wait_for_tools() {
    local tools_path="$1"

    # Check that the essential tools are available in the nested VM
    retry -n 10 --wait 1 remote.exec --reconnect "PATH=$tools_path:\$PATH:/usr/lib/python; export PATH; for tool in retry not MATCH NOMATCH; do command -v \$tool >/dev/null || { echo \"Missing nested test tool: \$tool\" >&2; exit 1; }; done"
}

nested_prepare_tools() {
    echo "Preparing test tools in nested vm"

    TOOLS_PATH=/writable/test-tools
    # The first time the nested VM is prepared, we need to copy the test tools over
    if ! remote.exec "test -d $TOOLS_PATH" &>/dev/null; then
        local tools_archive
        tools_archive="$(nested_create_tools_archive)"
        remote.push "$tools_archive"
        remote.exec "sudo mkdir -p $TOOLS_PATH && sudo tar -C $TOOLS_PATH -xf $(basename "$tools_archive") && sudo chown -R $NESTED_REMOTE_USER_NAME:$NESTED_REMOTE_USER_NAME $TOOLS_PATH && rm -f $(basename "$tools_archive")"
        echo "Test tools copied to nested vm"
    fi

    if ! remote.exec "grep -qE PATH=.*$TOOLS_PATH /etc/environment"; then
        # shellcheck disable=SC2016
        REMOTE_PATH="$(remote.exec 'echo $PATH')"
        remote.exec "echo PATH=$TOOLS_PATH:$REMOTE_PATH:/usr/lib/python | sudo tee -a /etc/environment"
        echo "PATH updated in /etc/environment"
    fi

    if [ -n "$TAG_FEATURES" ]; then
        # To cover also tests that don't repack the gadget snap, add feature tagging using env variable drop-ins
        remote.exec "printf 'SNAPD_DEBUG=1\nSNAPPY_TESTING=1\nSNAPD_TRACE=1\nSNAPD_JSON_LOGGING=1\nSNAP_LOG_TO_JOURNAL=1\n' | sudo tee -a /etc/environment"
        CONF_FILE=99-generate-coverage.conf
        while IFS= read -r line; do
            dir=$(sed -E 's|^(.*)\.in$|/etc/systemd/system/\1.d|' <<<"$line")
            remote.exec "sudo mkdir -p $dir"
            remote.exec "printf '[Service]\nEnvironment=SNAPD_DEBUG=1\nEnvironment=SNAPPY_TESTING=1\nEnvironment=SNAPD_TRACE=1\nEnvironment=SNAPD_JSON_LOGGING=1\n' | sudo tee $dir/$CONF_FILE"    
        done < <(find "$SPREAD_PATH"/data/systemd "$SPREAD_PATH"/data/systemd-user -type f -name '*.service.in' -exec basename {} \;)
        remote.exec "sudo systemctl daemon-reload"
        remote.exec "sudo systemctl restart snapd"
        remote.exec "sudo snap set system journal.persistent=true"
    fi

    nested_wait_for_tools "$TOOLS_PATH"
}

nested_enable_wip_features() {
    if [ $# -eq 0 ]; then
        echo "nested_enable_wip_features: at least one feature is required" >&2
        return 1
    fi

    local features
    features="$(IFS=,; echo "$*")"

    # work-in-progress features are enabled only through the environment of
    # snapd, use a drop-in so the setting persists across reboots
    remote.exec "sudo mkdir -p /etc/systemd/system/snapd.service.d"
    remote.exec "printf '[Service]\nEnvironment=SNAPD_WIP=%s\n' '$features' | sudo tee /etc/systemd/system/snapd.service.d/wip.conf"
    remote.exec "sudo systemctl daemon-reload"
    remote.exec "sudo systemctl restart snapd.service"
}

nested_fetch_spread() {
    mkdir -p "$NESTED_WORK_DIR"
    rm -f "$NESTED_WORK_DIR/spread"

    if os.query is-arm; then
        curl -s https://storage.googleapis.com/snapd-spread-tests/spread/spread-plus-arm64.tar.gz | tar -xz -C "$NESTED_WORK_DIR"
        echo "$NESTED_WORK_DIR/spread"
        return 
    fi

    if [ ! -f /snap/bin/spread-plus.spread ]; then
        snap install spread-plus --beta --devmode &>/dev/null
    fi
    echo "/snap/bin/spread-plus.spread"

}
