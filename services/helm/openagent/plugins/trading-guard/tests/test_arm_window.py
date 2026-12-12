"""Tests for arm-window.py's compute() seam.

Loaded via importlib because the script filename contains a hyphen and
is not a valid module identifier.
"""
import importlib.util
import unittest
from datetime import datetime, timezone
from pathlib import Path
from zoneinfo import ZoneInfo

_SCRIPT_PATH = (
    Path(__file__).resolve().parent.parent / "scripts" / "arm-window.py"
)
_spec = importlib.util.spec_from_file_location("arm_window", _SCRIPT_PATH)
arm_window = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(arm_window)

ET = ZoneInfo("America/New_York")


class ComputeTests(unittest.TestCase):
    def test_normal_thursday_morning(self):
        # 2026-01-08 is a Thursday. 10:00 ET -> expiry 16:15 ET same day.
        now = datetime(2026, 1, 8, 10, 0, tzinfo=ET).astimezone(timezone.utc)
        ttl, et_window, utc_window = arm_window.compute(now)

        self.assertEqual(ttl, 22500)  # 6h15m
        self.assertEqual(
            et_window, "2026-01-08 09:30-16:15 America/New_York"
        )
        # EST is UTC-5 in January.
        self.assertEqual(
            utc_window, "2026-01-08 14:30-2026-01-08 21:15 UTC"
        )

    def test_dst_spring_forward_day(self):
        # 2026-03-09 is a Monday, after the US DST switch (2026-03-08).
        # EDT is UTC-4.
        now = datetime(2026, 3, 9, 10, 0, tzinfo=ET).astimezone(timezone.utc)
        ttl, et_window, utc_window = arm_window.compute(now)

        self.assertEqual(ttl, 22500)
        self.assertEqual(
            et_window, "2026-03-09 09:30-16:15 America/New_York"
        )
        self.assertEqual(
            utc_window, "2026-03-09 13:30-2026-03-09 20:15 UTC"
        )

    def test_dst_fall_back_day(self):
        # 2026-11-02 is a Monday, after the US DST switch back (2026-11-01).
        # EST is UTC-5 again, one hour offset different from the spring case.
        now = datetime(2026, 11, 2, 10, 0, tzinfo=ET).astimezone(
            timezone.utc
        )
        ttl, et_window, utc_window = arm_window.compute(now)

        self.assertEqual(ttl, 22500)
        self.assertEqual(
            et_window, "2026-11-02 09:30-16:15 America/New_York"
        )
        self.assertEqual(
            utc_window, "2026-11-02 14:30-2026-11-02 21:15 UTC"
        )

        # Confirm the UTC offset differs by exactly one hour between the
        # spring-forward and fall-back cases for the same ET wall time.
        spring_now = datetime(2026, 3, 9, 10, 0, tzinfo=ET).astimezone(
            timezone.utc
        )
        fall_now = now
        self.assertEqual(
            (fall_now - spring_now).total_seconds() % 86400, 3600
        )

    def test_saturday_rolls_to_monday(self):
        # 2026-01-10 is a Saturday -> should roll to Monday 2026-01-12.
        now = datetime(2026, 1, 10, 10, 0, tzinfo=ET).astimezone(
            timezone.utc
        )
        ttl, et_window, utc_window = arm_window.compute(now)

        self.assertEqual(ttl, 195300)  # 54h15m
        self.assertEqual(
            et_window, "2026-01-12 09:30-16:15 America/New_York"
        )
        self.assertEqual(
            utc_window, "2026-01-12 14:30-2026-01-12 21:15 UTC"
        )

    def test_after_expiry_rolls_to_next_weekday(self):
        # 2026-01-08 is a Thursday; 17:00 ET is past the 16:15 expiry ->
        # rolls to the next weekday, Friday 2026-01-09.
        now = datetime(2026, 1, 8, 17, 0, tzinfo=ET).astimezone(
            timezone.utc
        )
        ttl, et_window, utc_window = arm_window.compute(now)

        self.assertEqual(ttl, 83700)  # 23h15m
        self.assertEqual(
            et_window, "2026-01-09 09:30-16:15 America/New_York"
        )
        self.assertEqual(
            utc_window, "2026-01-09 14:30-2026-01-09 21:15 UTC"
        )

    def test_format_ttl_drops_zero_components(self):
        self.assertEqual(arm_window.format_ttl(22500), "6h15m")
        self.assertEqual(arm_window.format_ttl(86400), "24h")
        self.assertEqual(arm_window.format_ttl(65), "1m5s")
        self.assertEqual(arm_window.format_ttl(5), "5s")
        self.assertEqual(arm_window.format_ttl(0), "0s")


if __name__ == "__main__":
    unittest.main()
