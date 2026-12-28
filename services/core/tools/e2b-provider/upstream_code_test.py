"""Only known error codes may enter refusal diagnostics."""
import unittest
from unittest.mock import patch

import httpx
import sdk


class UpstreamCodeTest(unittest.TestCase):
    def test_unknown_identifiers_preserve_only_status_and_retry_after(self):
        secret = 'private-account-secret'
        for body in ({'error_code': secret}, {'error': secret}, {'code': secret}, {'error': {'code': secret}},
                     {'error': {'type': secret}}, {'error': {'code': ['invalid']}}):
            with self.subTest(body=body), patch.dict(sdk.refusal, clear=True):
                transport = sdk.RefusalObserver(httpx.MockTransport(
                    lambda request: httpx.Response(429, headers={'Retry-After': '7'}, json=body)))
                transport.handle_request(httpx.Request('POST', 'https://example.invalid'))
                self.assertEqual(sdk.refused_upstream(429), {'Status': 429, 'RetryAfterSeconds': 7})

    def test_known_refusal_codes(self):
        self.assertEqual(sdk.upstream_code(b'{"error":{"code":"concurrency_limit_exceeded"}}'),
                         'concurrency_limit_exceeded')
        self.assertEqual(sdk.upstream_code(b'{"code":"rate_limit_exceeded"}'), 'rate_limit_exceeded')
        self.assertEqual(sdk.upstream_code(b'{"error_code":"sandbox_capacity_unavailable"}'),
                         'sandbox_capacity_unavailable')
        self.assertEqual(sdk.upstream_code(b'{"error_code":"sandbox_no_compatible_node"}'),
                         'sandbox_no_compatible_node')

    def test_only_control_plane_responses_confirm_recovery(self):
        with patch.object(sdk, 'api_answered', False), patch.dict(sdk.refusal, clear=True):
            for status in (429, 503, 200, 404):
                transport = sdk.RefusalObserver(httpx.MockTransport(
                    lambda request: httpx.Response(status, json={})))
                transport.handle_request(httpx.Request('GET', 'https://example.invalid'))
                self.assertEqual(sdk.api_answered, status not in (429, 503))
