"""Exercise the on-host UFW transaction without changing the test host's firewall."""

import ipaddress
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

# The production script uses Ubuntu's installed UFW backend to expand profile
# names and ranges. Supply rules in that same shape on non-Ubuntu CI hosts.
sys.modules["ufw.backend_iptables"] = SimpleNamespace(UFWBackendIptables=Mock())
import provision_ssh_firewall as policy


def rule(port="22", src="0.0.0.0/0", **extra):
    fields = dict(action="allow", protocol="tcp", dport=port, src=src, dst="0.0.0.0/0",
                  sport="any", interface_in="", dapp="", sapp="", direction="in",
                  forward=False, v6=False)
    fields.update(extra)
    return SimpleNamespace(**fields)


class PolicyRulesTest(unittest.TestCase):
    def setUp(self):
        self.sources = [ipaddress.ip_network("192.0.2.0/24"), ipaddress.ip_network("2001:db8::/64")]
        self.backend = policy.UFWBackendIptables.return_value
        self.backend.defaults = {"default_input_policy": "drop"}
        self.backend.use_ipv6.return_value = True

    def test_replaces_exact_public_ssh_only_in_descending_order(self):
        self.backend.get_rules.return_value = [
            rule(), rule("80"), rule("22", "192.0.2.17"), rule("any", direction="out"),
            rule("22", "::/0", dst="::/0", v6=True, dapp="OpenSSH"), rule("20:25", forward=True),
            rule("any", action="deny"), rule("22", protocol="udp"),
        ]
        self.backend.get_app_rules_from_system.return_value = [rule()]
        self.assertEqual(policy.public_ssh_rules(22, self.sources), [5, 1])

    def test_requires_owner_to_resolve_overlapping_custom_rules(self):
        for conflict in (rule("any"), rule("21:28,100"), rule("22", src="192.0.0.0/16"),
                         rule("22", "::/0", dst="::/0", interface_in="eth1"),
                         rule("22", dapp="OpenSSH"), rule("22", action="limit", sapp="App")):
            with self.subTest(conflict=conflict):
                self.backend.get_app_rules_from_system.return_value = [rule(), rule("443")]
                self.backend.get_rules.return_value = [conflict]
                with self.assertRaisesRegex(RuntimeError, "Narrow that rule"):
                    policy.public_ssh_rules(22, self.sources)

    def test_rejects_permissive_policy_before_mutating(self):
        self.backend.defaults = {"default_input_policy": "accept"}
        with self.assertRaisesRegex(RuntimeError, "incoming policy"):
            policy.public_ssh_rules(22, self.sources)


class VerificationTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.guard = root / "verification"
        self.guard.mkdir()
        self.confirmations = root / "confirmations"
        (self.confirmations / self.guard.name).mkdir(parents=True)
        self.dropins = root / "dropins"
        self.boot = root / "bootid"
        self.boot.write_text("original-boot")
        self.ufw = root / "ufw"
        self.ufw.mkdir()
        for name in policy.SNAPSHOT:
            (self.ufw / name).write_text("before-" + name)
        self.calls = []
        self.source = ipaddress.ip_network("192.0.2.11")
        self.active = False
        self.confirm = False

    def command(self, *args):
        self.calls.append(args)
        if args[0:3] == ("ufw", "prepend", "allow"):
            for name in policy.SNAPSHOT:
                (self.ufw / name).write_text("changed")
        if args == ("ufw", "--force", "enable") and self.confirm:
            (self.confirmations / self.guard.name / "confirmed").touch()

    def apply(self):
        status = "Status: " + ("active" if self.active else "inactive")
        with patch.object(policy, "UFW", self.ufw), patch.object(policy, "run", self.command), \
                patch.object(policy, "CONFIRMATIONS", self.confirmations), \
                patch.object(policy, "UFW_DROPINS", self.dropins), patch.object(policy, "BOOT_ID", self.boot), \
                patch.object(policy.subprocess, "check_output", return_value=status), \
                patch.object(policy, "public_ssh_rules", side_effect=[[2], [3], []]), \
                patch.object(policy.time, "monotonic", side_effect=[0, 121]):
            policy.apply(self.guard, 2222, [self.source])

    def test_fresh_ssh_confirmation_commits_policy(self):
        self.confirm = True
        self.apply()
        self.assertEqual(self.calls[0][0], "systemd-run")
        self.assertIn(("ufw", "prepend", "allow", "proto", "tcp", "from", str(self.source),
                       "to", "any", "port", "2222"), self.calls)
        self.assertIn(("ufw", "--force", "delete", "3"), self.calls)
        self.assertFalse((self.guard / "armed").exists())
        self.assertEqual((self.ufw / "user.rules").read_text(), "changed")

    def test_lost_connection_restores_rules_and_original_active_state(self):
        for active in (False, True):
            with self.subTest(active=active):
                self.calls.clear()
                self.active = active
                with self.assertRaisesRegex(RuntimeError, "could not reconnect"):
                    self.apply()
                self.assertIn(("ufw", "reload") if active else ("ufw", "--force", "disable"),
                              self.calls)
                for name in policy.SNAPSHOT:
                    self.assertEqual((self.ufw / name).read_text(), "before-" + name)
                self.assertFalse((self.guard / "armed").exists())

    def test_boot_restores_persistent_policy_before_ufw_starts(self):
        for name in policy.SNAPSHOT:
            (self.guard / name).write_text("original")
        (self.guard / "armed").touch()
        (self.guard / "boot-id").write_text("original-boot")
        with patch.object(policy, "BOOT_ID", self.boot), patch.object(policy, "UFW", self.ufw), \
                patch.object(policy, "run") as invoke:
            policy.restore(self.guard, before_boot=True)
            self.assertTrue((self.guard / "armed").exists())
            self.boot.write_text("next-boot")
            policy.restore(self.guard, before_boot=True)
            self.assertFalse((self.guard / "armed").exists())
            self.assertEqual((self.ufw / "ufw.conf").read_text(), "original")
            invoke.assert_not_called()


if __name__ == "__main__":
    unittest.main()
