#!/usr/bin/env python3
"""Compute the --ttl value a trading-arm invocation needs to cover one full
US East Coast trading session.

Session: 09:30-16:00 America/New_York.
Expiry: 16:15 ET same trading day (close + 15 minute buffer).
If `now` is already past today's 16:15 ET expiry, or today is a weekend,
the window rolls forward to the next weekday (Saturday/Sunday skipped).

Only ZoneInfo('America/New_York') is used for ET conversions -- never a
fixed UTC offset -- so DST transitions are handled correctly.
"""
from __future__ import annotations

import sys
from datetime import date, datetime, time, timedelta, timezone
from zoneinfo import ZoneInfo

ET = ZoneInfo("America/New_York")
SESSION_OPEN = time(9, 30)
EXPIRY_TIME = time(16, 15)
MAX_TTL_SECONDS = 86400


def _next_weekday(d: date) -> date:
    """Advance `d` by one day, then skip forward past any weekend."""
    d = d + timedelta(days=1)
    while d.weekday() >= 5:  # Saturday=5, Sunday=6
        d += timedelta(days=1)
    return d


def compute(now: datetime) -> tuple[int, str, str]:
    """Compute the ttl (in seconds) and ET/UTC window descriptions for `now`.

    `now` must be timezone-aware. Returns (ttl_seconds, et_window,
    utc_window). ttl_seconds is the raw (unclamped) seconds until the
    16:15 ET expiry; the caller is responsible for clamping to
    MAX_TTL_SECONDS and warning on it. Raises ValueError if the computed
    expiry is not strictly after `now`.
    """
    now_et = now.astimezone(ET)
    session_date = now_et.date()
    expiry_et = datetime.combine(session_date, EXPIRY_TIME, tzinfo=ET)

    if expiry_et.weekday() >= 5 or now_et >= expiry_et:
        session_date = _next_weekday(session_date)
        expiry_et = datetime.combine(session_date, EXPIRY_TIME, tzinfo=ET)

    if expiry_et <= now_et:
        raise ValueError(
            f"computed expiry {expiry_et.isoformat()} is not in the future "
            f"(now={now_et.isoformat()})"
        )

    ttl_seconds = int((expiry_et - now).total_seconds())

    open_et = datetime.combine(session_date, SESSION_OPEN, tzinfo=ET)
    open_utc = open_et.astimezone(timezone.utc)
    expiry_utc = expiry_et.astimezone(timezone.utc)

    et_window = (
        f"{session_date.isoformat()} {SESSION_OPEN.strftime('%H:%M')}-"
        f"{EXPIRY_TIME.strftime('%H:%M')} America/New_York"
    )
    utc_window = (
        f"{open_utc.strftime('%Y-%m-%d %H:%M')}-"
        f"{expiry_utc.strftime('%Y-%m-%d %H:%M')} UTC"
    )

    return ttl_seconds, et_window, utc_window


def format_ttl(seconds: int) -> str:
    """Format seconds as 'XhYmZs', dropping zero-valued components."""
    hours, rem = divmod(seconds, 3600)
    minutes, secs = divmod(rem, 60)
    parts = []
    if hours:
        parts.append(f"{hours}h")
    if minutes:
        parts.append(f"{minutes}m")
    if secs:
        parts.append(f"{secs}s")
    if not parts:
        parts.append("0s")
    return "".join(parts)


def main() -> None:
    now = datetime.now(timezone.utc)

    try:
        ttl_seconds, et_window, utc_window = compute(now)
    except ValueError as exc:
        print(f"arm-window: {exc}", file=sys.stderr)
        sys.exit(1)

    if ttl_seconds > MAX_TTL_SECONDS:
        print(
            f"arm-window: ttl {ttl_seconds}s exceeds max {MAX_TTL_SECONDS}s, "
            "clamping",
            file=sys.stderr,
        )
        ttl_seconds = MAX_TTL_SECONDS

    print(f"Window: {et_window} == {utc_window}", file=sys.stderr)
    print(f"--ttl {format_ttl(ttl_seconds)}")


if __name__ == "__main__":
    main()
