"""Reject partial provisioning gates, even when a parent test passed."""
import json
import sys
import unittest
from pathlib import Path


PROVIDER_PACKAGE = "github.com/homelab/bootstrap-home-infra/internal/gitops"
PROVIDER_CASES = {
    "TestMAASDHCPPlans/omitted",
    "TestMAASDHCPPlans/false",
    "TestMAASDHCPPlans/true",
    "TestMAASDHCPPlans/true/gateway",
    "TestMAASMigrationPlan/bootstrap-maas",
    "TestMAASMigrationPlan/bootstrap-maas/focal-first",
    "TestMAASMigrationPlan/bootstrap-maas/noble-first",
    "TestMAASMigrationPlan/key-create",
    "TestMAASMigrationPlan/maas-machines",
    "TestMAASMigrationPlan/protected-pool",
    "TestMAASProviderAllocation/manual_import",
    "TestMAASProviderAllocation/loopback",
}


def provider_tests(events):
    required = PROVIDER_CASES.copy()
    failed = False
    package_passed = False
    for line in events:
        event = json.loads(line)
        if event["Action"] == "output":
            print(event["Output"], end="")
        if event["Action"] == "fail":
            failed = True
        if event.get("Package") != PROVIDER_PACKAGE:
            continue
        if package_passed:
            raise SystemExit("Unexpected provider event after package pass")
        if event["Action"] == "pass":
            if "Test" in event:
                required.discard(event["Test"])
            else:
                package_passed = True
    if failed:
        raise SystemExit("MAAS provider tests failed")
    if required:
        raise SystemExit("Missing provider checks: " + ", ".join(sorted(required)))
    if not package_passed:
        raise SystemExit("Missing MAAS provider package pass")


class ProviderSuiteTests(unittest.TestCase):
    complete = json.dumps({"Action": "pass", "Package": PROVIDER_PACKAGE})

    def passed_cases(self, cases):
        return [json.dumps({"Action": "pass", "Package": PROVIDER_PACKAGE, "Test": name}) for name in cases]

    def test_missing_package_result(self):
        passes = self.passed_cases(PROVIDER_CASES)
        for end in ([], [json.dumps({"Action": "pass", "Package": "elsewhere"})], [passes[-1]]):
            with self.subTest(end=end), self.assertRaisesRegex(SystemExit, "package"):
                provider_tests(passes + end)

    def test_wrong_package_cases(self):
        passes = [line.replace(PROVIDER_PACKAGE, "elsewhere") for line in self.passed_cases(PROVIDER_CASES)]
        with self.assertRaisesRegex(SystemExit, "Missing provider checks"):
            provider_tests(passes + [self.complete])

    def test_premature_package_pass(self):
        with self.assertRaisesRegex(SystemExit, "after package pass"):
            provider_tests([self.complete] + self.passed_cases(PROVIDER_CASES))

    def test_package_failure_after_passing_subtests(self):
        passes = self.passed_cases(PROVIDER_CASES)
        provider_tests(passes + [self.complete])
        with self.assertRaisesRegex(SystemExit, "failed"):
            provider_tests(passes + [json.dumps({"Action": "fail"})])

    def test_missing_protected_pool(self):
        passes = self.passed_cases(PROVIDER_CASES - {"TestMAASMigrationPlan/protected-pool"})
        with self.assertRaisesRegex(SystemExit, "protected-pool"):
            provider_tests(passes + [self.complete])


def host_tests():
    loader = unittest.TestLoader()
    suite = unittest.TestSuite()
    suite.addTests(loader.loadTestsFromTestCase(ProviderSuiteTests))
    for module in ("test_dns_guard", "test_images", "test_network"):
        cases = loader.loadTestsFromName(module)
        if loader.errors:
            raise SystemExit("\n".join(loader.errors))
        if not cases.countTestCases():
            raise SystemExit(f"No checks found in {module}")
        checks = {case.id() for group in cases for case in group}
        if module == "test_network" and "test_network.NetworkTests.test_selected_address" not in checks:
            raise SystemExit("Missing MAAS network check test_selected_address")
        if module == "test_dns_guard":
            for name in ("failed_supervisor_repair_requires_verified_inhibitor",
                         "failed_supervisor_interrupted_repair_rechecks_state",
                         "bpf_attributes_have_zero_padded_storage"):
                if f"test_dns_guard.GuardTests.test_{name}" not in checks:
                    raise SystemExit(f"Missing MAAS DNS guard check {name}")
            if "test_dns_guard.WiringTests.test_installed_supervisor_survives_combined_resets" not in checks:
                raise SystemExit("Missing installed MAAS supervisor combined reset regression")
            for name in ("inspection_failure_blocks_before_refusal", "bootstrap_checks_all_local_addresses"):
                if f"test_dns_guard.WiringTests.test_{name}" not in checks:
                    raise SystemExit(f"Missing MAAS host check {name}")
            for name in ("inventory_failure_blocks_before_refusal", "missing_unit_refuses_without_installation",
                         "recovery_and_repeat"):
                if f"test_dns_guard.WiringTests.test_day_two_{name}" not in checks:
                    raise SystemExit(f"Missing MAAS day-two check {name}")
        suite.addTests(cases)
    result = unittest.TextTestRunner(verbosity=2).run(suite)
    if not result.wasSuccessful() or result.skipped:
        raise SystemExit("MAAS host tests failed or were skipped")


if __name__ == "__main__":
    if sys.argv[1:] == ["provider"]:
        provider_tests(sys.stdin)
    elif sys.argv[1:] == ["host"]:
        host_tests()
    else:
        raise SystemExit(f"Usage: {Path(__file__).name} host|provider")
