"""Apply a source-restricted UFW policy and restore it if Launchctl cannot reconnect."""

import fcntl
import gettext
import ipaddress
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time

from ufw.backend_iptables import UFWBackendIptables

gettext.install("ufw")
UFW = Path("/etc/ufw")
SNAPSHOT = ("user.rules", "user6.rules", "ufw.conf")
UFW_DROPINS = Path("/etc/systemd/system/ufw.service.d")
CONFIRMATIONS = Path("/run/launchctl-ssh-verify")
BOOT_ID = Path("/proc/sys/kernel/random/boot_id")


def boot_hook(guard):
    return UFW_DROPINS / ("launchctl-ssh-" + guard.name + ".conf")


def run(*args):
    subprocess.run(args, check=True, timeout=30)


def involves_ssh(rule, port):
    if rule.forward or rule.direction != "in" or rule.action not in ("allow", "limit"):
        return False
    if rule.protocol not in ("tcp", "any"):
        return False
    if rule.dport == "any":
        return True
    for ports in rule.dport.split(","):
        ends = ports.split(":")
        if int(ends[0]) <= port <= int(ends[-1]):
            return True
    return False


def public_ssh_rules(port, sources):
    # UFW expands application profiles and service names into these port ranges.
    backend = UFWBackendIptables(False)
    if backend.defaults["default_input_policy"] not in ("drop", "reject"):
        raise RuntimeError("Set UFW's incoming policy to deny before restricting SSH.")
    if Path("/proc/sys/net/ipv6").exists() and not backend.use_ipv6():
        raise RuntimeError("Enable IPv6 filtering in UFW before restricting SSH.")
    remove = []
    for number, rule in enumerate(backend.get_rules(), start=1):
        if not involves_ssh(rule, port):
            continue
        network = ipaddress.ip_network(rule.src, strict=False)
        if any(network.version == src.version and network.subnet_of(src) for src in sources):
            continue
        # Replace a public, SSH-only default. A wider or custom rule needs an
        # owner's decision. Silently deleting it could break another service.
        # Deleting a profile by number can remove every port in that profile.
        # Only consume the stock OpenSSH shape, with exactly one stored rule.
        simple_profile = not rule.dapp or (
            rule.dapp == "OpenSSH" and len(backend.get_app_rules_from_system(rule, rule.v6)) == 1
        )
        if (rule.dport == str(port) and network.prefixlen == 0
                and rule.dst in ("0.0.0.0/0", "::/0") and rule.sport == "any"
                and not rule.interface_in and simple_profile and not rule.sapp):
            remove.append(number)
        else:
            raise RuntimeError(f"UFW rule {number} permits SSH outside the management ranges. "
                               "Narrow that rule before retrying provisioning.")
    return remove[::-1]


def restore(guard, *, before_boot=False):
    # A timer and the provisioning task may discover the failure together.
    with (guard / "transaction.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        armed = guard / "armed"
        if not armed.exists():
            return
        if before_boot and (guard / "boot-id").read_text() == BOOT_ID.read_text():
            return
        for name in SNAPSHOT:
            shutil.copy2(guard / name, UFW / name)
        # During boot, ufw.service itself will apply these restored files.
        if not before_boot:
            if (guard / "was-active").exists():
                run("ufw", "--force", "enable")
                run("ufw", "reload")
            else:
                run("ufw", "--force", "disable")
            shutil.copy2(guard / "ufw.conf", UFW / "ufw.conf")
        armed.unlink()


def apply(guard, port, sources):
    # Abort on conflicting rules before issuing any mutating UFW commands.
    public_ssh_rules(port, sources)
    status = subprocess.check_output(["ufw", "status"], text=True, timeout=30)
    if status.startswith("Status: active"):
        (guard / "was-active").touch()
    elif not status.startswith("Status: inactive"):
        raise RuntimeError("Could not determine whether UFW is active.")
    for name in SNAPSHOT:
        shutil.copy2(UFW / name, guard / name)

    # /run and transient timers disappear at reboot. Before UFW next starts,
    # recover the persistent snapshot if this transaction was interrupted.
    (guard / "boot-id").write_text(BOOT_ID.read_text())
    UFW_DROPINS.mkdir(mode=0o755, exist_ok=True)
    boot_hook(guard).write_text(
        f"[Service]\nExecStartPre=/bin/sh -c 'if test -e {guard}/armed; "
        f"then exec /usr/bin/python3 -I {guard}/policy.py restore-on-boot; fi'\n"
    )
    unit = "launchctl-ssh-" + guard.name
    # The timer also handles abrupt provisioning/worker termination.
    run("systemd-run", "--quiet", "--on-active=180s", "--timer-property=AccuracySec=1s",
        "--unit=" + unit, sys.executable, "-I", __file__, "restore")
    armed = guard / "armed"
    armed.touch()
    try:
        with (guard / "transaction.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            for source in sources:
                run("ufw", "prepend", "allow", "proto", "tcp", "from", str(source),
                    "to", "any", "port", str(port))
            for number in public_ssh_rules(port, sources):
                run("ufw", "--force", "delete", str(number))
            if public_ssh_rules(port, sources):
                raise RuntimeError("UFW still contains a public SSH rule; restoring the previous policy.")
            run("ufw", "allow", "80")
            run("ufw", "allow", "443")
            run("ufw", "--force", "enable")
        print(f"::LAUNCH::verify_ssh_firewall::{guard.name}", flush=True)
        deadline = time.monotonic() + 120
        while not (CONFIRMATIONS / guard.name / "confirmed").exists():
            if not armed.exists() or time.monotonic() >= deadline:
                raise RuntimeError("Launchctl could not reconnect after restricting SSH.")
            time.sleep(1)
        with (guard / "transaction.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            # If the timer restored the old policy, a late connection to that
            # policy cannot authorize the proposed restriction.
            armed.unlink()
    finally:
        restore(guard)
        run("systemctl", "stop", unit + ".timer")


def clean(guard):
    confirmation = CONFIRMATIONS / guard.name
    if confirmation.exists():
        shutil.rmtree(confirmation)
    if not (guard / "armed").exists():
        boot_hook(guard).unlink(missing_ok=True)
        shutil.rmtree(guard)


def main():
    os.environ["LC_ALL"] = "C"
    guard = Path(__file__).resolve().parent
    if sys.argv[1] in ("restore", "restore-on-boot"):
        restore(guard, before_boot=sys.argv[1] == "restore-on-boot")
        # The task normally cleans its own state. If the host rebooted or
        # the process died, the recovery service is its last owner.
        with (guard.parent / "provision.lock").open("a") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return
            if not (guard / "armed").exists() and guard.exists():
                clean(guard)
        return
    confirmation = CONFIRMATIONS / guard.name
    with (guard.parent / "provision.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if any(guard.parent.glob("*/armed")):
                raise RuntimeError("A previous SSH policy is awaiting firewall rollback; retry shortly.")
            CONFIRMATIONS.mkdir(mode=0o700, exist_ok=True)
            confirmation.mkdir(mode=0o700)
            apply(guard, int(sys.argv[2]), [ipaddress.ip_network(value) for value in sys.argv[3:]])
        finally:
            clean(guard)


if __name__ == "__main__":
    main()
