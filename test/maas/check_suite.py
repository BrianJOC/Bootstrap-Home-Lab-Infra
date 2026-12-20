"""Reject partial provisioning gates, even when a parent test passed."""
import json
import sys
import unittest
from pathlib import Path


PROVIDER_CASES = {
    "TestMAASDHCPPlans/omitted",
    "TestMAASDHCPPlans/false",
    "TestMAASDHCPPlans/true",
    "TestMAASDHCPPlans/true/gateway",
    "TestMAASMigrationPlan/bootstrap-maas",
    "TestMAASMigrationPlan/key-create",
    "TestMAASMigrationPlan/maas-machines",
    "TestMAASMigrationPlan/protected-pool",
    "TestMAASProviderAllocation/manual_import",
    "TestMAASProviderAllocation/loopback",
}


def provider_tests(events):
    required = PROVIDER_CASES.copy()
    failed = False
    for line in events:
        event = json.loads(line)
        if event["Action"] == "output":
            print(event["Output"], end="")
        if event["Action"] == "pass":
            required.discard(event.get("Test"))
        if event["Action"] == "fail":
            failed = True
    if failed:
        raise SystemExit("MAAS provider tests failed")
    if required:
        raise SystemExit("Missing provider checks: " + ", ".join(sorted(required)))


class ProviderSuiteTests(unittest.TestCase):
    def passed_cases(self, cases):
        return [json.dumps({"Action": "pass", "Test": name}) for name in cases]

    def test_package_failure_after_passing_subtests(self):
        passes = self.passed_cases(PROVIDER_CASES)
        provider_tests(passes + [json.dumps({"Action": "pass"})])
        with self.assertRaisesRegex(SystemExit, "failed"):
            provider_tests(passes + [json.dumps({"Action": "fail"})])

    def test_missing_protected_pool(self):
        passes = self.passed_cases(PROVIDER_CASES - {"TestMAASMigrationPlan/protected-pool"})
        with self.assertRaisesRegex(SystemExit, "protected-pool"):
            provider_tests(passes + [json.dumps({"Action": "pass"})])


def host_tests():
    loader = unittest.TestLoader()
    suite = unittest.TestSuite()
    suite.addTests(loader.loadTestsFromTestCase(ProviderSuiteTests))
    for module in ("test_dns_guard", "test_images"):
        cases = loader.loadTestsFromName(module)
        if not cases.countTestCases():
            raise SystemExit(f"No checks found in {module}")
        if module == "test_dns_guard":
            checks = {case.id() for group in cases for case in group}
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
