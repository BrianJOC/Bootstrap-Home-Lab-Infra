"""Reject partial provisioning gates, even when a parent test passed."""
import json
import sys
import unittest
from pathlib import Path


def provider_tests(events):
    required = {
        "TestMAASDHCPPlans/omitted",
        "TestMAASDHCPPlans/false",
        "TestMAASDHCPPlans/true",
        "TestMAASDHCPPlans/true/gateway",
        "TestMAASMigrationPlan/bootstrap-maas",
        "TestMAASMigrationPlan/key-create",
        "TestMAASMigrationPlan/maas-machines",
        "TestMAASProviderAllocation/manual_import",
        "TestMAASProviderAllocation/loopback",
    }
    for line in events:
        event = json.loads(line)
        if event["Action"] == "output":
            print(event["Output"], end="")
        if event["Action"] == "pass":
            required.discard(event.get("Test"))
    if required:
        raise SystemExit("Missing provider checks: " + ", ".join(sorted(required)))


def host_tests():
    loader = unittest.TestLoader()
    suite = unittest.TestSuite()
    for module in ("test_dns_guard", "test_images"):
        cases = loader.loadTestsFromName(module)
        if not cases.countTestCases():
            raise SystemExit(f"No checks found in {module}")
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
