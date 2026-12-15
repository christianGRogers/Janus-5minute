import contextlib
import io
import os
import sys
import unittest
from unittest.mock import MagicMock, patch

sys.path.insert(0, os.path.dirname(__file__))

import place_order as po  # noqa: E402


_VALID_HEX = "A1b2C3d4" * 8
_VALID_LOWER = f"0x{_VALID_HEX.lower()}"
_DUMMY_KEY = "0x" + ("11" * 32)
_DUMMY_ADDR = "0x" + ("22" * 20)


def _make_fake_clients():
    l1_client = MagicMock()
    l1_client.create_or_derive_api_key.return_value = {"apiKey": "k"}

    l2_client = MagicMock()
    l2_client.get_balance_allowance.return_value = {"balance": "100.0"}
    l2_client.get_markets.return_value = []
    l2_client.get_order_book.return_value = None
    l2_client.create_and_post_order.return_value = {
        "orderID": "ord-1",
        "status": "matched",
        "makingAmount": "5",
        "takingAmount": "10",
    }
    cls = MagicMock(side_effect=[l1_client, l2_client])
    return cls, l1_client, l2_client


class PlaceOrderBuilderCodeTests(unittest.TestCase):
    def _base_env(self, **extra):
        env = {
            "PRIVATE_KEY": _DUMMY_KEY,
            "PROXY_ADDRESS": _DUMMY_ADDR,
        }
        env.update(extra)
        return env

    def _run_place_order(self, env_vars, client_cls):
        stdout_buf = io.StringIO()
        stderr_buf = io.StringIO()
        with patch.dict(os.environ, env_vars, clear=True), \
             patch.object(po, "ClobClient", client_cls), \
             contextlib.redirect_stdout(stdout_buf), \
             contextlib.redirect_stderr(stderr_buf):
            res = po.place_order("tok-1", 0.50, 10, "BUY")
        return res, stdout_buf.getvalue(), stderr_buf.getvalue()

    def test_unset_or_blank_omits_builder_config_everywhere(self):
        for val in ("", "   \t\n "):
            mock_cls, _, _ = _make_fake_clients()
            res, out, _ = self._run_place_order(self._base_env(POLYMARKET_BUILDER_CODE=val), mock_cls)
            self.assertTrue(res["success"])
            self.assertEqual(out, "")
            self.assertEqual(len(mock_cls.call_args_list), 2)
            for call in mock_cls.call_args_list:
                self.assertNotIn("builder_config", call.kwargs)

    def test_valid_builder_code_attaches_only_on_l2_client(self):
        for raw in (f"  0X{_VALID_HEX} ", f"  {_VALID_HEX} "):
            mock_cls, _, _ = _make_fake_clients()
            res, out, _ = self._run_place_order(self._base_env(POLYMARKET_BUILDER_CODE=raw), mock_cls)
            self.assertTrue(res["success"])
            self.assertEqual(out, "")
            l1_call, l2_call = mock_cls.call_args_list
            self.assertNotIn("builder_config", l1_call.kwargs)
            self.assertNotIn("creds", l1_call.kwargs)
            self.assertEqual(l2_call.kwargs["creds"], {"apiKey": "k"})
            self.assertIn("builder_config", l2_call.kwargs)
            self.assertEqual(l2_call.kwargs["builder_config"].builder_code, _VALID_LOWER)

    def test_invalid_or_zero_builder_code_warns_to_stderr_only_and_succeeds(self):
        bad_vals = (
            "not-hex",
            "0x1234",
            "0x" + ("ab" * 33),
            "0x" + ("0" * 64),
            "0" * 64,
        )
        for bad in bad_vals:
            mock_cls, _, _ = _make_fake_clients()
            res, out, err = self._run_place_order(self._base_env(POLYMARKET_BUILDER_CODE=bad), mock_cls)
            self.assertTrue(res["success"])
            self.assertEqual(out, "")
            self.assertIn("WARNING:", err)
            self.assertIn("POLYMARKET_BUILDER_CODE", err)
            l1_call, l2_call = mock_cls.call_args_list
            self.assertNotIn("builder_config", l1_call.kwargs)
            self.assertNotIn("builder_config", l2_call.kwargs)

    def test_incompatible_client_signature_warns_to_stderr_only(self):
        instances = []

        class LegacyClobClient:
            def __init__(self, host, key, chain_id, signature_type, funder, creds=None):
                self.creds = creds
                instances.append(self)

            def create_or_derive_api_key(self):
                return {"apiKey": "k"}

            def get_balance_allowance(self, params=None):
                return {"balance": "100.0"}

            def get_markets(self):
                return []

            def get_order_book(self, token_id):
                return None

            def create_and_post_order(self, *args, **kwargs):
                return {"orderID": "ord-legacy", "status": "matched"}

        res, out, err = self._run_place_order(
            self._base_env(POLYMARKET_BUILDER_CODE=_VALID_LOWER),
            LegacyClobClient,
        )
        self.assertTrue(res["success"])
        self.assertEqual(res["orderID"], "ord-legacy")
        self.assertEqual(out, "")
        self.assertIn("WARNING:", err)
        self.assertIn("builder_config", err)
        self.assertEqual(len(instances), 2)
        self.assertIsNone(instances[0].creds)
        self.assertEqual(instances[1].creds, {"apiKey": "k"})


if __name__ == "__main__":
    unittest.main()
