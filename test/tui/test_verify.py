"""Offline negative controls for the disposable terminal checks."""

from contextlib import redirect_stderr
import io
import unittest
from unittest.mock import patch

import verify


class VerificationTests(unittest.TestCase):
    def test_explicit_disposable_only(self):
        for args in ([], ["--disp"], ["--disposable", "--target", "192.0.2.1"]):
            with self.subTest(args=args), patch("sys.argv", ["verify.py", *args]):
                with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as error:
                    verify.main()
                self.assertEqual(error.exception.code, 2)

    def test_trust_requires_full_fixture_identity_and_action(self):
        fingerprint = "SHA256:" + "a" * 43
        fields = [
            'Target "127.0.0.1:2222"',
            "Address 127.0.0.1:2222",
            "Algorithm ecdsa-sha2-nistp256",
            "Fingerprint " + fingerprint,
            "Trust and remember? [y/N]",
            "Y Accept N / Enter Decline Esc Cancel",
        ]
        screen = "\n".join(fields)
        verify.check_first(screen, fingerprint)
        for field in fields:
            with self.subTest(field=field), self.assertRaises(AssertionError):
                verify.check_first(screen.replace(field, field[:-1]), fingerprint)
        with self.assertRaises(AssertionError):
            verify.check_first(screen.replace("127.0.0.1", "192.0.2.1"), fingerprint)
        with self.assertRaises(AssertionError):
            verify.check_first(screen.replace(fields[1], fields[1] + "2"), fingerprint)

    def test_reject_unrequested_or_missing_work(self):
        start = {"msg": "stage started", "stage": "config-collection"}
        finish = {"msg": "stage complete", "stage": "config-collection"}
        verify.check_stages([start, finish], "succeeded")
        verify.check_stages([], "cancelled")
        for events in ([], [finish], [start], [start, finish, {"msg": "stage started", "stage": "dns"}]):
            with self.subTest(events=events), self.assertRaises(AssertionError):
                verify.check_stages(events, "succeeded")
