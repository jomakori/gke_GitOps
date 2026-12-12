"""Tests for the sanctioned trading-arm CLI allowance (SANCTIONED_ARM_CLI /
_is_sanctioned_arm_cli) added to trading-guard's control 2.

Loads __init__.py directly via importlib (the package name has a hyphen, so
it cannot be imported normally) and drives the real ``_on_pre_tool_call``
hook plus the ``_is_sanctioned_arm_cli`` helper. Assertions are on
``reason_code`` / ``reason_detail`` (structured) — never on message prose.
"""

from __future__ import annotations

import importlib.util
import os
import sys
import unittest

_MODULE_PATH = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "__init__.py"
)

_spec = importlib.util.spec_from_file_location("trading_guard_under_test", _MODULE_PATH)
assert _spec is not None and _spec.loader is not None
trading_guard = importlib.util.module_from_spec(_spec)
sys.modules[_spec.name] = trading_guard
_spec.loader.exec_module(trading_guard)


SANCTIONED_ARGS = "--data-dir /data --per-order-cap-cents 5000 --daily-cap-cents 15000 --ttl 6h"


class TestArmCliAllowance(unittest.TestCase):
    def setUp(self) -> None:
        # Force the engine's compiled default arm path regardless of any
        # ambient env override, so the literal paths below line up with
        # arm_file_path()/nonce_sidecar_path().
        os.environ.pop(trading_guard.ARM_FILE_ENV, None)
        trading_guard.reset_state()

    def _call(self, tool_name: str, args: dict) -> dict | None:
        return trading_guard._on_pre_tool_call(tool_name=tool_name, args=args, turn_id="t1")

    # -- bare / pathed sanctioned CLI invocations: allowed ------------------

    def test_bare_trading_arm_with_caps_allowed(self):
        command = f"trading-arm {SANCTIONED_ARGS}"
        self.assertTrue(trading_guard._is_sanctioned_arm_cli(command))
        result = self._call("terminal", {"command": command})
        self.assertIsNone(result)

    def test_pathed_trading_arm_with_caps_allowed(self):
        command = f"/usr/local/bin/trading-arm {SANCTIONED_ARGS}"
        self.assertTrue(trading_guard._is_sanctioned_arm_cli(command))
        result = self._call("terminal", {"command": command})
        self.assertIsNone(result)

    # -- sanctioned CLI redirected into the arm file: still refused ---------

    def test_sanctioned_cli_redirected_to_arm_file_refused(self):
        command = f"trading-arm {SANCTIONED_ARGS} > /data/arm/trading-mcp.armed.json"
        result = self._call("terminal", {"command": command})
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_ARM_FILE)

    # -- direct writes to the arm file via terminal: refused -----------------

    def test_echo_redirect_to_arm_file_refused(self):
        command = "echo '{}' > /data/arm/trading-mcp.armed.json"
        result = self._call("terminal", {"command": command})
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_ARM_FILE)

    def test_cp_onto_arm_file_basename_refused(self):
        command = "cp /tmp/x trading-mcp.armed.json"
        result = self._call("terminal", {"command": command})
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_ARM_FILE)

    def test_sed_inplace_on_arm_file_refused(self):
        command = "sed -i s/a/b/ /data/arm/trading-mcp.armed.json"
        result = self._call("terminal", {"command": command})
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_ARM_FILE)

    # -- write_file against the arm file / nonce sidecar: refused -----------

    def test_write_file_arm_file_refused(self):
        result = self._call("write_file", {"path": "/data/arm/trading-mcp.armed.json"})
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_ARM_FILE)

    def test_write_file_nonce_sidecar_refused(self):
        result = self._call(
            "write_file", {"path": "/data/arm/trading-mcp.armed.json.nonces.json"}
        )
        self.assertIsNotNone(result)
        self.assertEqual(result["reason_code"], trading_guard.CODE_ARM_FILE_TAMPER)
        self.assertEqual(result["reason_detail"], trading_guard.DETAIL_NONCE_SIDECAR)

    # -- helper-level: missing a required cap flag is not sanctioned --------

    def test_cli_without_daily_cap_not_sanctioned(self):
        command = "trading-arm --data-dir /data --per-order-cap-cents 5000 --ttl 6h"
        self.assertFalse(trading_guard._is_sanctioned_arm_cli(command))


if __name__ == "__main__":
    unittest.main()
